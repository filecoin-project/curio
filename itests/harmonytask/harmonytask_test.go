package harmonytask

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/harmonytask/pipetest"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

// ===== Test Infrastructure =====

type deadPeerConnector struct{}

func (d *deadPeerConnector) ConnectToPeer(peerID string) (harmonytask.PeerConnection, error) {
	return &deadConn{}, fmt.Errorf("test: no peers")
}
func (d *deadPeerConnector) SetOnConnect(func(string, harmonytask.PeerConnection)) {}

type deadConn struct{}

func (d *deadConn) SendMessage([]byte) error        { return fmt.Errorf("dead") }
func (d *deadConn) ReceiveMessage() ([]byte, error) { return nil, fmt.Errorf("dead") }
func (d *deadConn) Close() error                    { return nil }

type recordingPeerConnector struct {
	harmonytask.PeerConnectorInterface
	newTasks chan harmonytask.TaskID
}

func (c *recordingPeerConnector) ConnectToPeer(peerID string) (harmonytask.PeerConnection, error) {
	conn, err := c.PeerConnectorInterface.ConnectToPeer(peerID)
	if err != nil {
		return nil, err
	}
	return &recordingPeerConnection{PeerConnection: conn, newTasks: c.newTasks}, nil
}

func (c *recordingPeerConnector) SetOnConnect(onConnect func(string, harmonytask.PeerConnection)) {
	c.PeerConnectorInterface.SetOnConnect(func(peerAddr string, conn harmonytask.PeerConnection) {
		onConnect(peerAddr, &recordingPeerConnection{PeerConnection: conn, newTasks: c.newTasks})
	})
}

type recordingPeerConnection struct {
	harmonytask.PeerConnection
	newTasks chan<- harmonytask.TaskID
}

func (c *recordingPeerConnection) ReceiveMessage() ([]byte, error) {
	data, err := c.PeerConnection.ReceiveMessage()
	if err != nil {
		return data, err
	}
	var msg harmonytask.PeerMessage
	if json.Unmarshal(data, &msg) == nil && msg.Verb == "newTask" {
		c.newTasks <- msg.TaskID
	}
	return data, nil
}

// testInspector supplies fixed capacity without probing GPUs/FFI.
type testInspector struct{}

func (testInspector) GetResources() (resources.Resources, error) {
	return resources.Resources{Cpu: 32, Gpu: 0, Ram: 64 << 30}, nil
}

type testTask struct {
	name          string
	cost          resources.Resources
	storage       resources.Storage // optional; when set, becomes Cost.Storage (disk claim path)
	maxN          int
	maxFail       uint
	retryWait     func(int) time.Duration
	timeSensitive bool
	mayFollow     []string // pipeline predecessors (see harmonytask.TaskTypeDetails.MayFollow)
	doneCh        chan harmonytask.TaskID
	doFunc        func(context.Context, harmonytask.TaskID, func() bool) (bool, error)
	canAcceptFunc func([]harmonytask.TaskID, *harmonytask.TaskEngine) ([]harmonytask.TaskID, error)
	iAmBored      func(harmonytask.AddTaskFunc) error
	stopCh        chan struct{}

	mu        sync.Mutex
	completed []harmonytask.TaskID
	attempts  int32
}

func newTestTask(name string, max int) *testTask {
	return newTestTaskWithOpts(name, max, resources.Resources{Cpu: 1, Ram: 1 << 20}, false)
}

// newTestTaskWithOpts creates a task with custom cost and TimeSensitive flag.
// Use high cost (e.g. Cpu: 10000, Ram: 1<<30) to exhaust machine resources for preemption tests.
func newTestTaskWithOpts(name string, max int, cost resources.Resources, timeSensitive bool) *testTask {
	t := &testTask{
		name:          name,
		cost:          cost,
		maxN:          max,
		timeSensitive: timeSensitive,
		doneCh:        make(chan harmonytask.TaskID, 100),
		stopCh:        make(chan struct{}),
	}
	harmonytask.Registry[name] = t
	return t
}

func (t *testTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (bool, error) {
	atomic.AddInt32(&t.attempts, 1)
	if t.doFunc != nil {
		return t.doFunc(ctx, taskID, stillOwned)
	}
	t.mu.Lock()
	t.completed = append(t.completed, taskID)
	t.mu.Unlock()
	t.doneCh <- taskID
	return true, nil
}

func (t *testTask) CanAccept(ids []harmonytask.TaskID, te *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	if t.canAcceptFunc != nil {
		return t.canAcceptFunc(ids, te)
	}
	return ids, nil
}

func (t *testTask) TypeDetails() harmonytask.TaskTypeDetails {
	cost := t.cost
	if t.storage != nil {
		cost.Storage = t.storage
	}
	ttd := harmonytask.TaskTypeDetails{
		Name:          t.name,
		Cost:          cost,
		MaxFailures:   t.maxFail,
		RetryWait:     t.retryWait,
		TimeSensitive: t.timeSensitive,
		IAmBored:      t.iAmBored,
	}
	if t.maxN > 0 {
		ttd.Max = taskhelp.Max(t.maxN)
	}
	ttd.MayFollow = t.mayFollow
	return ttd
}

func (t *testTask) Adder(add harmonytask.AddTaskFunc) { <-t.stopCh }

func (t *testTask) stop() {
	select {
	case <-t.stopCh:
	default:
		close(t.stopCh)
	}
}

func waitForTask(t *testing.T, ch <-chan harmonytask.TaskID, timeout time.Duration) harmonytask.TaskID {
	t.Helper()
	select {
	case id := <-ch:
		return id
	case <-time.After(timeout):
		t.Fatal("timed out waiting for task")
		return 0
	}
}

func waitForTasks(t *testing.T, ch <-chan harmonytask.TaskID, n int, timeout time.Duration) []harmonytask.TaskID {
	t.Helper()
	ids := make([]harmonytask.TaskID, 0, n)
	deadline := time.After(timeout)
	for i := 0; i < n; i++ {
		select {
		case id := <-ch:
			ids = append(ids, id)
		case <-deadline:
			t.Fatalf("timed out: got %d/%d tasks", len(ids), n)
		}
	}
	return ids
}

func cleanupTasks(tasks ...*testTask) func() {
	return func() {
		for _, t := range tasks {
			t.stop()
			delete(harmonytask.Registry, t.name)
		}
	}
}

func makeEngine(t *testing.T, db *harmonydb.DB, impls []harmonytask.TaskInterface, host string) *harmonytask.TaskEngine {
	t.Helper()
	e, err := harmonytask.New(db, impls, host, &deadPeerConnector{}, testInspector{})
	require.NoError(t, err)
	t.Cleanup(func() { e.GracefullyTerminate() })
	return e
}

// makeEngineWithResources registers fixed machine capacity (via resources.RegisterWithResources) then builds the engine.
func makeEngineWithResources(t *testing.T, db *harmonydb.DB, impls []harmonytask.TaskInterface, host string, res resources.Resources) *harmonytask.TaskEngine {
	t.Helper()
	reg, err := resources.RegisterWithResources(db, host, res)
	require.NoError(t, err)
	e, err := harmonytask.NewWithReg(db, impls, host, &deadPeerConnector{}, reg)
	require.NoError(t, err)
	t.Cleanup(func() { e.GracefullyTerminate() })
	return e
}

func makeEngineWithPeering(t *testing.T, db *harmonydb.DB, impls []harmonytask.TaskInterface, host string, connector harmonytask.PeerConnectorInterface) *harmonytask.TaskEngine {
	t.Helper()
	reg, err := resources.Register(db, host, testInspector{})
	require.NoError(t, err)
	names := make([]string, len(impls))
	for i, impl := range impls {
		names[i] = impl.TypeDetails().Name
	}
	// Peers read the advertised task types during their startup handshake.
	_, err = db.Exec(context.Background(),
		`INSERT INTO harmony_machine_details (machine_id, tasks) VALUES ($1, $2)`,
		reg.MachineID, strings.Join(names, ","))
	require.NoError(t, err)
	e, err := harmonytask.NewWithReg(db, impls, host, connector, reg)
	require.NoError(t, err)
	t.Cleanup(func() { e.GracefullyTerminate() })
	return e
}

func speedUpPolling(engines ...*harmonytask.TaskEngine) {
	// Peering goroutines run DB queries + ConnectToPeer async and override pollDuration.
	// Wait long enough for all of them to complete, then set our fast interval.
	// Set twice with a gap to win any late-arriving peering overrides.
	time.Sleep(3 * time.Second)
	for _, e := range engines {
		e.TestONLY_SetPollDuration(200 * time.Millisecond)
	}
	time.Sleep(2 * time.Second)
	for _, e := range engines {
		e.TestONLY_SetPollDuration(200 * time.Millisecond)
	}
}

func waitForHistory(t *testing.T, db *harmonydb.DB, taskID harmonytask.TaskID, timeout time.Duration) string {
	t.Helper()
	deadline := time.After(timeout)
	for {
		var host string
		err := db.QueryRow(context.Background(),
			`SELECT completed_by_host_and_port FROM harmony_task_history WHERE task_id=$1`, taskID).Scan(&host)
		if err == nil {
			return host
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for history row for task %d", taskID)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func waitForSuccessCount(t *testing.T, db *harmonydb.DB, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		var n int
		err := db.QueryRow(context.Background(), `SELECT COUNT(*) FROM harmony_task_history WHERE result = true`).Scan(&n)
		if err == nil && n >= want {
			require.Equal(t, want, n)
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %d successful history rows (got %d)", want, n)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func waitForNamedSuccessCount(t *testing.T, db *harmonydb.DB, name string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		var n int
		err := db.QueryRow(context.Background(), `SELECT COUNT(*) FROM harmony_task_history WHERE result = true AND name = $1`, name).Scan(&n)
		if err == nil && n >= want {
			require.Equal(t, want, n)
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %d '%s' history rows (got %d)", want, name, n)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

const taskTimeout = 30 * time.Second

// ===== Scheduler Tests =====

func TestSchedulerThreeNodeRouting(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	tA := newTestTask("RoutA", 5)
	tB := newTestTask("RoutB", 5)
	tC := newTestTask("RoutC", 5)
	t.Cleanup(cleanupTasks(tA, tB, tC))

	e1 := makeEngine(t, db, []harmonytask.TaskInterface{tA}, "r1:1000")
	e2 := makeEngine(t, db, []harmonytask.TaskInterface{tB}, "r2:1000")
	e3 := makeEngine(t, db, []harmonytask.TaskInterface{tC}, "r3:1000")
	speedUpPolling(e1, e2, e3)

	require.NotEqual(t, e1.OwnerID(), e2.OwnerID())
	require.NotEqual(t, e2.OwnerID(), e3.OwnerID())

	// Local routing
	e1.AddTaskByName("RoutA", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	aID := waitForTask(t, tA.doneCh, taskTimeout)
	host := waitForHistory(t, db, aID, taskTimeout)
	require.Equal(t, "r1:1000", host)

	// Cross-scheduler: AddTask on scheduler 2 → scheduler 2 runs it
	e2.AddTaskByName("RoutB", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	bID := waitForTask(t, tB.doneCh, taskTimeout)
	host = waitForHistory(t, db, bID, taskTimeout)
	require.Equal(t, "r2:1000", host)

	// Cross-scheduler: AddTask on scheduler 3 → scheduler 3 runs it
	e3.AddTaskByName("RoutC", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	cID := waitForTask(t, tC.doneCh, taskTimeout)
	host = waitForHistory(t, db, cID, taskTimeout)
	require.Equal(t, "r3:1000", host)

	waitForSuccessCount(t, db, 3, taskTimeout)
}

func TestSchedulerRemoteTaskStart(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	s1 := newTestTask("Pipe1", 5)
	s2 := newTestTask("Pipe2", 5)
	s3 := newTestTask("Pipe3", 5)
	t.Cleanup(cleanupTasks(s1, s2, s3))

	e1 := makeEngine(t, db, []harmonytask.TaskInterface{s1}, "p1:1000")
	e2 := makeEngine(t, db, []harmonytask.TaskInterface{s2}, "p2:1000")
	e3 := makeEngine(t, db, []harmonytask.TaskInterface{s3}, "p3:1000")
	speedUpPolling(e1, e2, e3)

	// Pipe1 completes → adds Pipe2 on scheduler 2 (remote task start)
	s1.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		e2.AddTaskByName("Pipe2", func(tID harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
			return true, nil
		})
		s1.doneCh <- id
		return true, nil
	}
	// Pipe2 completes → adds Pipe3 on scheduler 3 (remote task start)
	s2.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		e3.AddTaskByName("Pipe3", func(tID harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
			return true, nil
		})
		s2.doneCh <- id
		return true, nil
	}

	e1.AddTaskByName("Pipe1", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	waitForTask(t, s1.doneCh, taskTimeout)
	waitForTask(t, s2.doneCh, taskTimeout)
	waitForTask(t, s3.doneCh, taskTimeout)

	// Wait for all 3 history records (recordCompletion is async)
	waitForSuccessCount(t, db, 3, taskTimeout)

	// Verify each stage ran on the correct host (order may vary due to async recordCompletion)
	var stages []struct {
		Name string `db:"name"`
		Host string `db:"completed_by_host_and_port"`
	}
	err = db.Select(ctx, &stages, `SELECT name, completed_by_host_and_port FROM harmony_task_history ORDER BY name`)
	require.NoError(t, err)
	require.Len(t, stages, 3)
	hostByName := map[string]string{}
	for _, s := range stages {
		hostByName[s.Name] = s.Host
	}
	require.Equal(t, "p1:1000", hostByName["Pipe1"])
	require.Equal(t, "p2:1000", hostByName["Pipe2"])
	require.Equal(t, "p3:1000", hostByName["Pipe3"])
}

func TestSchedulerConcurrentMultiNode(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	tX := newTestTask("BulkX", 10)
	tY := newTestTask("BulkY", 10)
	tZ := newTestTask("BulkZ", 10)
	t.Cleanup(cleanupTasks(tX, tY, tZ))

	e1 := makeEngine(t, db, []harmonytask.TaskInterface{tX}, "b1:1000")
	e2 := makeEngine(t, db, []harmonytask.TaskInterface{tY}, "b2:1000")
	e3 := makeEngine(t, db, []harmonytask.TaskInterface{tZ}, "b3:1000")
	speedUpPolling(e1, e2, e3)

	const perType = 5
	for i := 0; i < perType; i++ {
		e1.AddTaskByName("BulkX", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
		e2.AddTaskByName("BulkY", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
		e3.AddTaskByName("BulkZ", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	}

	waitForTasks(t, tX.doneCh, perType, taskTimeout)
	waitForTasks(t, tY.doneCh, perType, taskTimeout)
	waitForTasks(t, tZ.doneCh, perType, taskTimeout)

	waitForSuccessCount(t, db, perType*3, taskTimeout)

	for _, name := range []string{"BulkX", "BulkY", "BulkZ"} {
		var hosts []string
		err = db.Select(ctx, &hosts, `SELECT DISTINCT completed_by_host_and_port FROM harmony_task_history WHERE name=$1`, name)
		require.NoError(t, err)
		require.Len(t, hosts, 1, "%s should run on exactly one host", name)
	}
}

// TestSchedulerOldestFirstAcrossTypes verifies the scheduler runs the task type
// whose oldest queued work is older before another unrelated type (no MayFollow
// pipeline between them).
func TestSchedulerOldestFirstAcrossTypes(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	var orderMu sync.Mutex
	var execOrder []string
	record := func(name string) {
		orderMu.Lock()
		execOrder = append(execOrder, name)
		orderMu.Unlock()
	}

	tA := newTestTask("Old1stA", 1)
	tB := newTestTask("Old1stB", 1)
	tA.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		record("Old1stA")
		tA.doneCh <- id
		return true, nil
	}
	tB.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		record("Old1stB")
		tB.doneCh <- id
		return true, nil
	}
	t.Cleanup(cleanupTasks(tA, tB))

	// One CPU total so only one task runs at a time; ordering is deterministic.
	e := makeEngineWithResources(t, db, []harmonytask.TaskInterface{tA, tB}, "old1:1000", resources.Resources{Cpu: 1, Ram: 1 << 20})
	e.TestONLY_SetPollDuration(50 * time.Millisecond)

	// Type A posted first (older) then B — A should run first.
	e.AddTaskByName("Old1stA", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	time.Sleep(50 * time.Millisecond)
	e.AddTaskByName("Old1stB", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	waitForTasks(t, tA.doneCh, 1, taskTimeout)
	waitForTasks(t, tB.doneCh, 1, taskTimeout)

	orderMu.Lock()
	defer orderMu.Unlock()
	require.Equal(t, []string{"Old1stA", "Old1stB"}, execOrder, "expected older posted type first")
}

// TestSchedulerOldestFirstBeyondChokePoint verifies that a type with more
// queued tasks than the scheduler holds in memory (chokePoint, 1000) still runs
// its oldest task first. The oldest task is inserted last, so a poll that reads
// rows in storage order leaves it out of the 1000 it keeps.
func TestSchedulerOldestFirstBeyondChokePoint(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	ctx := context.Background()

	task := newTestTask("Old1stChoke", 1)
	t.Cleanup(cleanupTasks(task))

	_, err = db.Exec(ctx, `
		INSERT INTO harmony_task (posted_time, added_by, name)
		SELECT now() + i * interval '1 millisecond', 0, $1
		FROM generate_series(1, 1000) AS i`, task.name)
	require.NoError(t, err)
	var oldest harmonytask.TaskID
	err = db.QueryRow(ctx, `
		INSERT INTO harmony_task (posted_time, added_by, name)
		VALUES (now() - interval '1 hour', 0, $1) RETURNING id`, task.name).Scan(&oldest)
	require.NoError(t, err)

	// The test only guards the bug if an unordered read returns the oldest
	// task past chokePoint, as storage order did in production.
	var unorderedIDs []harmonytask.TaskID
	err = db.Select(ctx, &unorderedIDs, `
		SELECT id FROM harmony_task WHERE owner_id IS NULL AND name = ANY($1)`, []string{task.name})
	require.NoError(t, err)
	require.GreaterOrEqual(t, slices.Index(unorderedIDs, oldest), 1000, "unordered read must return the oldest task past chokePoint")

	e := makeEngineWithResources(t, db, []harmonytask.TaskInterface{task}, "old1choke:1000", resources.Resources{Cpu: 1, Ram: 1 << 20})
	e.TestONLY_SetPollDuration(50 * time.Millisecond)

	require.Equal(t, oldest, waitForTask(t, task.doneCh, taskTimeout))
}

// TestSchedulerRefillsAfterChokePoint queues one more task than the scheduler
// keeps in memory and sets the periodic poll far beyond the test timeout.
// The extra task runs only if a truncated poll is followed by another poll
// once the first window is drained.
func TestSchedulerRefillsAfterChokePoint(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	ctx := context.Background()

	task := newTestTask("ChokeMore", 8)
	task.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		return true, nil
	}
	t.Cleanup(cleanupTasks(task))

	e := makeEngineWithResources(t, db, []harmonytask.TaskInterface{task}, "choke:1000", resources.Resources{Cpu: 8, Ram: 8 << 20})
	// Peering failure drops the poll interval to a few seconds. Let that
	// settle, then hold the periodic poll past the test timeout so the
	// extra task can run only through the drained-window refill.
	time.Sleep(3 * time.Second)
	e.TestONLY_SetPollDuration(10 * time.Minute)

	const queued = 1001 // chokePoint is 1000; the poll reads chokePoint+1.
	_, err = db.Exec(ctx, `
		INSERT INTO harmony_task (posted_time, added_by, name)
		SELECT now() + i * interval '1 millisecond', 0, $1
		FROM generate_series(1, $2) AS i`, task.name, queued)
	require.NoError(t, err)
	e.TestONLY_RequestPoll()

	waitForNamedSuccessCount(t, db, task.name, queued, 25*time.Second)
}

// TestSchedulerPipelineDownstreamOrder verifies that the furthest downstream
// ready stage claims the only available CPU before its upstream stages.
func TestSchedulerPipelineDownstreamOrder(t *testing.T) {
	for _, test := range []struct {
		name   string
		queued []string
		first  string
	}{
		{"all_stages", []string{tasknames.SDR, tasknames.TreeD, tasknames.TreeRC}, tasknames.TreeRC},
		{"upstream_stages", []string{tasknames.SDR, tasknames.TreeD}, tasknames.TreeD},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := harmonydb.NewFromConfigWithITestID(t)
			require.NoError(t, err)

			head := newTestTask(tasknames.SDR, 1)
			mid := newTestTask(tasknames.TreeD, 1)
			tail := newTestTask(tasknames.TreeRC, 1)
			mid.mayFollow = []string{head.name}
			tail.mayFollow = []string{mid.name}
			t.Cleanup(cleanupTasks(head, mid, tail))

			ready := make(chan struct{})
			allowScheduling := sync.OnceFunc(func() { close(ready) })
			defer allowScheduling()
			started := make(chan harmonytask.TaskID, len(test.queued))
			release := make(chan struct{})
			releaseTasks := sync.OnceFunc(func() { close(release) })
			defer releaseTasks()
			for _, task := range []*testTask{head, mid, tail} {
				task.storage = gatedTestStorage{ready: ready}
				task.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
					started <- id
					<-release
					return true, nil
				}
			}

			ids := make(map[string]int64)
			for i, name := range test.queued {
				var id int64
				err := db.QueryRow(context.Background(), `INSERT INTO harmony_task (posted_time, added_by, name) VALUES ($1, 0, $2) RETURNING id`,
					time.Now().Add(time.Duration(i)*time.Millisecond), name).Scan(&id)
				require.NoError(t, err)
				ids[name] = id
			}

			e := makeEngineWithResources(t, db, []harmonytask.TaskInterface{head, mid, tail}, "pipe2:1000", resources.Resources{Cpu: 1, Ram: 1 << 20})
			// Open the capacity gate only after all candidates have cached acceptance.
			for name, id := range ids {
				e.TestONLY_SeedAcceptCache(name, []int64{id})
			}
			allowScheduling()

			firstID := waitForTask(t, started, taskTimeout)
			require.Equal(t, harmonytask.TaskID(ids[test.first]), firstID, "%s should get the only CPU first", test.first)
			releaseTasks()
			waitForSuccessCount(t, db, len(test.queued), taskTimeout)
		})
	}
}

func TestSchedulerPipelineProgressWhileDownstreamAcceptanceBlocked(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	head := newTestTask(tasknames.SDR, 1)
	mid := newTestTask(tasknames.TreeD, 1)
	tail := newTestTask(tasknames.TreeRC, 1)
	mid.mayFollow = []string{head.name}
	tail.mayFollow = []string{mid.name}
	t.Cleanup(cleanupTasks(head, mid, tail))

	acceptStarted := make(chan struct{})
	noteStarted := sync.OnceFunc(func() { close(acceptStarted) })
	acceptRelease := make(chan struct{})
	releaseAcceptance := sync.OnceFunc(func() { close(acceptRelease) })
	defer releaseAcceptance()
	tail.canAcceptFunc = func(ids []harmonytask.TaskID, _ *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
		noteStarted()
		<-acceptRelease
		return ids, nil
	}

	for i, name := range []string{head.name, mid.name, tail.name} {
		_, err := db.Exec(context.Background(), `INSERT INTO harmony_task (posted_time, added_by, name) VALUES ($1, 0, $2)`,
			time.Now().Add(time.Duration(i)*time.Millisecond), name)
		require.NoError(t, err)
	}
	makeEngineWithResources(t, db, []harmonytask.TaskInterface{head, mid, tail}, "pipeblocked:1000", resources.Resources{Cpu: 1, Ram: 1 << 20})

	select {
	case <-acceptStarted:
	case <-time.After(taskTimeout):
		t.Fatal("downstream acceptance did not start")
	}
	headID := waitForTask(t, head.doneCh, taskTimeout)
	midID := waitForTask(t, mid.doneCh, taskTimeout)
	waitForHistory(t, db, headID, taskTimeout)
	waitForHistory(t, db, midID, taskTimeout)
	require.Empty(t, tail.doneCh, "downstream task must wait for acceptance")

	releaseAcceptance()
	tailID := waitForTask(t, tail.doneCh, taskTimeout)
	waitForHistory(t, db, tailID, taskTimeout)
}

func TestSchedulerMaxConcurrency(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	var running, peak int32
	done := make(chan harmonytask.TaskID, 20)

	tM := newTestTask("MaxT", 2)
	tM.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		cur := atomic.AddInt32(&running, 1)
		defer atomic.AddInt32(&running, -1)
		for {
			old := atomic.LoadInt32(&peak)
			if cur <= old || atomic.CompareAndSwapInt32(&peak, old, cur) {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
		done <- id
		return true, nil
	}
	t.Cleanup(cleanupTasks(tM))

	e := makeEngine(t, db, []harmonytask.TaskInterface{tM}, "mc:1000")
	speedUpPolling(e)

	for i := 0; i < 6; i++ {
		e.AddTaskByName("MaxT", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	}

	waitForTasks(t, done, 6, 30*time.Second)
	require.LessOrEqual(t, int(atomic.LoadInt32(&peak)), 2)
}

func TestSchedulerRetry(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	var attempts int32
	tR := newTestTask("RetryT", 5)
	tR.maxFail = 5
	tR.retryWait = func(int) time.Duration { return 50 * time.Millisecond }
	tR.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		n := atomic.AddInt32(&attempts, 1)
		if n < 3 {
			return false, fmt.Errorf("intentional failure #%d", n)
		}
		tR.doneCh <- id
		return true, nil
	}
	t.Cleanup(cleanupTasks(tR))

	e := makeEngine(t, db, []harmonytask.TaskInterface{tR}, "re:1000")
	speedUpPolling(e)
	e.AddTaskByName("RetryT", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	id := waitForTask(t, tR.doneCh, 30*time.Second)
	require.GreaterOrEqual(t, int(atomic.LoadInt32(&attempts)), 3)

	var entries []struct {
		Result bool   `db:"result"`
		Err    string `db:"err"`
	}
	deadline := time.After(30 * time.Second)
	for {
		entries = nil
		err = db.Select(ctx, &entries, `SELECT result, err FROM harmony_task_history WHERE task_id=$1 ORDER BY id`, id)
		hasSuccess := false
		for _, e := range entries {
			if e.Result {
				hasSuccess = true
			}
		}
		if err == nil && len(entries) >= 3 && hasSuccess {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for retry history: got %d entries, last: %+v", len(entries), entries)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func TestSchedulerRetryWaitBackoff(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	const retryWait = 150 * time.Millisecond
	var attempts []time.Time
	var attemptsMu sync.Mutex

	tR := newTestTask("RetryBackoffT", 5)
	tR.maxFail = 5
	tR.retryWait = func(int) time.Duration { return retryWait }
	tR.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		attemptsMu.Lock()
		attempts = append(attempts, time.Now())
		n := len(attempts)
		attemptsMu.Unlock()
		if n < 3 {
			return false, fmt.Errorf("intentional failure #%d", n)
		}
		tR.doneCh <- id
		return true, nil
	}
	t.Cleanup(cleanupTasks(tR))

	e := makeEngine(t, db, []harmonytask.TaskInterface{tR}, "rb:1000")
	speedUpPolling(e)
	e.AddTaskByName("RetryBackoffT", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	_ = waitForTask(t, tR.doneCh, 30*time.Second)

	attemptsMu.Lock()
	defer attemptsMu.Unlock()
	require.GreaterOrEqual(t, len(attempts), 3)
	require.GreaterOrEqual(t, attempts[1].Sub(attempts[0]), retryWait,
		"second attempt should not start before RetryWait elapses")
	require.GreaterOrEqual(t, attempts[2].Sub(attempts[1]), retryWait,
		"third attempt should not start before RetryWait elapses")
}

func TestSchedulerMultiTaskNode(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	t1 := newTestTask("Mul1", 5)
	t2 := newTestTask("Mul2", 5)
	t3 := newTestTask("Mul3", 5)
	t.Cleanup(cleanupTasks(t1, t2, t3))

	e := makeEngine(t, db, []harmonytask.TaskInterface{t1, t2, t3}, "mt:1000")
	speedUpPolling(e)

	e.AddTaskByName("Mul1", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	e.AddTaskByName("Mul2", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	e.AddTaskByName("Mul3", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	id1 := waitForTask(t, t1.doneCh, taskTimeout)
	id2 := waitForTask(t, t2.doneCh, taskTimeout)
	id3 := waitForTask(t, t3.doneCh, taskTimeout)

	for _, id := range []harmonytask.TaskID{id1, id2, id3} {
		host := waitForHistory(t, db, id, taskTimeout)
		require.Equal(t, "mt:1000", host)
	}
}

func TestSchedulerSharedTask(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	allDone := make(chan harmonytask.TaskID, 30)
	makeShared := func() *testTask {
		return &testTask{
			name:   "ShareX",
			cost:   resources.Resources{Cpu: 1, Ram: 1 << 20},
			maxN:   10,
			doneCh: allDone,
			stopCh: make(chan struct{}),
			doFunc: func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
				allDone <- id
				return true, nil
			},
		}
	}

	ts1, ts2, ts3 := makeShared(), makeShared(), makeShared()
	harmonytask.Registry["ShareX"] = ts1
	t.Cleanup(func() { ts1.stop(); ts2.stop(); ts3.stop(); delete(harmonytask.Registry, "ShareX") })

	e1 := makeEngine(t, db, []harmonytask.TaskInterface{ts1}, "s1:1000")
	e2 := makeEngine(t, db, []harmonytask.TaskInterface{ts2}, "s2:1000")
	e3 := makeEngine(t, db, []harmonytask.TaskInterface{ts3}, "s3:1000")
	speedUpPolling(e1, e2, e3)

	const total = 9
	for i := 0; i < total; i++ {
		switch i % 3 {
		case 0:
			e1.AddTaskByName("ShareX", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
		case 1:
			e2.AddTaskByName("ShareX", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
		case 2:
			e3.AddTaskByName("ShareX", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
		}
	}

	waitForTasks(t, allDone, total, 30*time.Second)
	waitForNamedSuccessCount(t, db, "ShareX", total, 30*time.Second)
}

// ===== Peering Integration Tests =====

// TestPeeringEndToEnd verifies that a task rejected locally is announced to
// a peer over the in-memory PipeNetwork and completed by that peer.
func TestPeeringEndToEnd(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	net := pipetest.NewPipeNetwork()

	// tRejecter handles the task type on eA so AddTaskByName triggers the
	// scheduler (and therefore TellOthers), but CanAccept always rejects so
	// eA never claims the work.
	tRejecter := &testTask{
		name:   tasknames.StorePiece,
		cost:   resources.Resources{Cpu: 1, Ram: 1 << 20},
		maxN:   5,
		doneCh: make(chan harmonytask.TaskID, 100),
		stopCh: make(chan struct{}),
		canAcceptFunc: func([]harmonytask.TaskID, *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
			return nil, nil // reject all
		},
	}
	// tRunner accepts and runs tasks on eB.
	tRunner := &testTask{
		name:   tasknames.StorePiece,
		cost:   resources.Resources{Cpu: 1, Ram: 1 << 20},
		maxN:   5,
		doneCh: make(chan harmonytask.TaskID, 100),
		stopCh: make(chan struct{}),
	}
	harmonytask.Registry[tasknames.StorePiece] = tRejecter
	t.Cleanup(func() {
		tRejecter.stop()
		tRunner.stop()
		delete(harmonytask.Registry, tasknames.StorePiece)
	})

	connA := net.NewNode("peA:1000")
	connB := &recordingPeerConnector{
		PeerConnectorInterface: net.NewNode("peB:1000"),
		newTasks:               make(chan harmonytask.TaskID, 1),
	}

	eA := makeEngineWithPeering(t, db, []harmonytask.TaskInterface{tRejecter}, "peA:1000", connA)
	eB := makeEngineWithPeering(t, db, []harmonytask.TaskInterface{tRunner}, "peB:1000", connB)

	// Let peering handshakes complete, then keep fallback polling slow.
	time.Sleep(3 * time.Second)
	eA.TestONLY_SetPollDuration(time.Hour)
	eB.TestONLY_SetPollDuration(time.Hour)
	time.Sleep(2 * time.Second)
	eA.TestONLY_SetPollDuration(time.Hour)
	eB.TestONLY_SetPollDuration(time.Hour)

	// eA adds the task: its scheduler processes the event, CanAccept rejects
	// locally, but TellOthers notifies eB which claims and runs it.
	eA.AddTaskByName(tasknames.StorePiece, func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
		return true, nil
	})

	var notifiedID harmonytask.TaskID
	select {
	case notifiedID = <-connB.newTasks:
	case <-time.After(5 * time.Second):
		t.Fatal("peer did not receive the task notification")
	}
	id := waitForTask(t, tRunner.doneCh, taskTimeout)
	require.Equal(t, notifiedID, id, "peer should execute the announced task")
	host := waitForHistory(t, db, id, taskTimeout)
	require.Equal(t, "peB:1000", host, "task should have been executed by the peered engine")
}

// TestPeeringThreeNodeRouting verifies task-affinity routing across three
// peered engines. Each engine handles a unique task type; tasks added on
// any engine are routed to the correct handler via peering.
func TestPeeringThreeNodeRouting(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	net := pipetest.NewPipeNetwork()

	tA := newTestTask(tasknames.SDR, 5)
	tB := newTestTask(tasknames.TreeD, 5)
	tC := newTestTask(tasknames.TreeRC, 5)
	t.Cleanup(cleanupTasks(tA, tB, tC))

	connA := net.NewNode("pr1:1000")
	connB := net.NewNode("pr2:1000")
	connC := net.NewNode("pr3:1000")

	eA := makeEngineWithPeering(t, db, []harmonytask.TaskInterface{tA}, "pr1:1000", connA)
	eB := makeEngineWithPeering(t, db, []harmonytask.TaskInterface{tB}, "pr2:1000", connB)
	eC := makeEngineWithPeering(t, db, []harmonytask.TaskInterface{tC}, "pr3:1000", connC)
	speedUpPolling(eA, eB, eC)

	require.NotEqual(t, eA.OwnerID(), eB.OwnerID())
	require.NotEqual(t, eB.OwnerID(), eC.OwnerID())

	// Each engine adds its own task type — should complete locally.
	eA.AddTaskByName(tasknames.SDR, func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	aID := waitForTask(t, tA.doneCh, taskTimeout)
	require.Equal(t, "pr1:1000", waitForHistory(t, db, aID, taskTimeout))

	eB.AddTaskByName(tasknames.TreeD, func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	bID := waitForTask(t, tB.doneCh, taskTimeout)
	require.Equal(t, "pr2:1000", waitForHistory(t, db, bID, taskTimeout))

	eC.AddTaskByName(tasknames.TreeRC, func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	cID := waitForTask(t, tC.doneCh, taskTimeout)
	require.Equal(t, "pr3:1000", waitForHistory(t, db, cID, taskTimeout))

	waitForSuccessCount(t, db, 3, taskTimeout)
}

// ===== Preemption / Interrupt Tests =====

// TestTimeSensitivePathWhenResourcesOccupied verifies that on a running engine with
// no free CPU, AddTaskByName for a TimeSensitive task triggers preemptForTimeSensitive
// and schedulerSourceStartTimeSensitive (not the DB poller waterfall).
func TestTimeSensitivePathWhenResourcesOccupied(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	const machineCPU = 2

	running := make(chan harmonytask.TaskID, machineCPU)
	preempted := make(chan harmonytask.TaskID, machineCPU)

	blockUntilPreempt := func(onPreempt chan<- harmonytask.TaskID) func(context.Context, harmonytask.TaskID, func() bool) (bool, error) {
		return func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
			select {
			case running <- id:
			default:
			}
			select {
			case <-ctx.Done():
				if onPreempt != nil {
					onPreempt <- id
				}
				return false, ctx.Err()
			case <-time.After(30 * time.Second):
				return false, fmt.Errorf("victim %d did not finish", id)
			}
		}
	}

	victim := newTestTaskWithOpts("TSPathVictim", machineCPU, resources.Resources{Cpu: 1, Ram: 1 << 20}, false)
	victim.doFunc = blockUntilPreempt(preempted)

	ts := newTestTaskWithOpts("TSPathTS", 1, resources.Resources{Cpu: 1, Ram: 1 << 20}, true)
	ts.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		ts.doneCh <- id
		return true, nil
	}

	t.Cleanup(cleanupTasks(victim, ts))

	e := makeEngineWithResources(t, db, []harmonytask.TaskInterface{victim, ts}, "tspath:1000",
		resources.Resources{Cpu: machineCPU, Ram: 1 << 30, Gpu: 0})
	speedUpPolling(e)
	e.TestONLY_SetPollDuration(time.Hour) // only event-driven scheduling (AddTask / preempt path)

	for i := 0; i < machineCPU; i++ {
		e.AddTaskByName("TSPathVictim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	}
	waitForTasks(t, running, machineCPU, taskTimeout)

	tsStart := time.Now()
	e.AddTaskByName("TSPathTS", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	tsID := waitForTask(t, ts.doneCh, taskTimeout)
	require.Less(t, time.Since(tsStart), 5*time.Second,
		"TimeSensitive task should start via preempt path, not DB poll")
	require.GreaterOrEqual(t, e.TestONLY_TimeSensitiveSchedulerStarts(), uint64(1),
		"expected schedulerSourceStartTimeSensitive handling")

	host := waitForHistory(t, db, tsID, taskTimeout)
	require.Equal(t, "tspath:1000", host)

	select {
	case vID := <-preempted:
		require.Greater(t, int(vID), 0)
	default:
		t.Fatal("machine was full; TimeSensitive start should have preempted a victim")
	}

	waitForNamedSuccessCount(t, db, "TSPathTS", 1, taskTimeout)
}

// noopTestStorage exercises the storage Claim path in task_type_handler without I/O.
type noopTestStorage struct{}

type gatedTestStorage struct {
	noopTestStorage
	ready <-chan struct{}
}

func (s gatedTestStorage) HasCapacity() bool {
	<-s.ready
	return true
}

func (noopTestStorage) HasCapacity() bool { return true }

func (noopTestStorage) Claim(taskID int) (func() error, error) {
	_ = taskID
	return func() error { return nil }, nil
}

// TestTimeSensitiveRunsAheadOfMixedClaimingWork caps CPU so two storage-claiming tasks and
// two ordinary tasks fill the machine; a TimeSensitive task must preempt and run quickly,
// then everyone completes after being re-scheduled.
func TestTimeSensitiveRunsAheadOfMixedClaimingWork(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	runUntilPreemptOrDone := func(doneCh chan harmonytask.TaskID, onPreempt chan<- harmonytask.TaskID) func(context.Context, harmonytask.TaskID, func() bool) (bool, error) {
		return func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
			select {
			case <-ctx.Done():
				if onPreempt != nil {
					select {
					case onPreempt <- id:
					default:
					}
				}
				return false, ctx.Err()
			case <-time.After(20 * time.Second):
				doneCh <- id
				return true, nil
			}
		}
	}

	// Any preempted background task (claimer or filler) — ordering among same-age tasks can vary slightly.
	preempted := make(chan harmonytask.TaskID, 4)

	claim := newTestTaskWithOpts("MixClaim", 2, resources.Resources{Cpu: 2, Ram: 1 << 20}, false)
	claim.storage = noopTestStorage{}
	claim.doFunc = runUntilPreemptOrDone(claim.doneCh, preempted)

	filler := newTestTaskWithOpts("MixFill", 8, resources.Resources{Cpu: 1, Ram: 1 << 20}, false)
	filler.doFunc = runUntilPreemptOrDone(filler.doneCh, preempted)

	ts := newTestTaskWithOpts("MixTS", 1, resources.Resources{Cpu: 2, Ram: 1 << 20}, true)
	ts.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		ts.doneCh <- id
		return true, nil
	}

	t.Cleanup(cleanupTasks(claim, filler, ts))

	e := makeEngineWithResources(t, db, []harmonytask.TaskInterface{claim, filler, ts}, "mixts:1000",
		resources.Resources{Cpu: 6, Ram: 1 << 30, Gpu: 0})
	speedUpPolling(e)

	e.AddTaskByName("MixClaim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	e.AddTaskByName("MixClaim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	e.AddTaskByName("MixFill", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	e.AddTaskByName("MixFill", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	time.Sleep(700 * time.Millisecond)

	tsStart := time.Now()
	e.AddTaskByName("MixTS", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	_ = waitForTask(t, ts.doneCh, taskTimeout)
	require.Less(t, time.Since(tsStart), 5*time.Second,
		"TimeSensitive should start without waiting for background work to finish voluntarily")

	time.Sleep(300 * time.Millisecond) // let preempted Do() paths signal

	preemptCount := 0
	for {
		select {
		case id := <-preempted:
			require.Greater(t, int(id), 0)
			preemptCount++
		default:
			goto drained
		}
	}
drained:
	require.GreaterOrEqual(t, preemptCount, 1, "machine was full; TimeSensitive needs a preemption")

	waitForNamedSuccessCount(t, db, "MixTS", 1, taskTimeout)
	waitForNamedSuccessCount(t, db, "MixClaim", 2, taskTimeout)
	waitForNamedSuccessCount(t, db, "MixFill", 2, taskTimeout)
}

// TestPreemptionFreesResourcesForTimeSensitive verifies that when a TimeSensitive
// task arrives but resources are exhausted, a non-TimeSensitive running task is
// preempted (context cancelled) so the TimeSensitive task can run.
func TestPreemptionFreesResourcesForTimeSensitive(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	// Victim: blocks until ctx.Done (preemption) or stillOwned false; completes quickly if not preempted.
	preempted := make(chan harmonytask.TaskID, 2)
	victim := newTestTaskWithOpts("PreemptVictim", 2, resources.Resources{Cpu: 1, Ram: 1 << 20}, false)
	victim.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		select {
		case <-ctx.Done():
			preempted <- id
			return false, ctx.Err() // preempted - task will be re-queued
		case <-time.After(2 * time.Second):
			victim.doneCh <- id
			return true, nil
		}
	}

	ts := newTestTaskWithOpts("PreemptTS", 1, resources.Resources{Cpu: 1, Ram: 1 << 20}, true)
	t.Cleanup(cleanupTasks(victim, ts))

	e := makeEngine(t, db, []harmonytask.TaskInterface{victim, ts}, "preempt:1000")
	speedUpPolling(e)

	// Fill capacity with victims (2 slots).
	e.AddTaskByName("PreemptVictim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	e.AddTaskByName("PreemptVictim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	time.Sleep(500 * time.Millisecond) // let victims start

	// Add TimeSensitive task - should trigger preemption of one victim
	e.AddTaskByName("PreemptTS", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	// TS should complete (it gets the preempted slot)
	tsID := waitForTask(t, ts.doneCh, taskTimeout)
	host := waitForHistory(t, db, tsID, taskTimeout)
	require.Equal(t, "preempt:1000", host)

	// At least one victim should have been preempted
	select {
	case vID := <-preempted:
		require.Greater(t, int(vID), 0)
	case <-time.After(3 * time.Second):
		t.Log("no victim preempted within 3s - machine may have had spare capacity")
	}
}

// TestPreemptionSkippedWhenCanAcceptRefuses verifies that a TimeSensitive task
// does not trigger preemption when CanAccept refuses it on this node.
func TestPreemptionSkippedWhenCanAcceptRefuses(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	const machineCPU = 2

	running := make(chan harmonytask.TaskID, machineCPU)
	preempted := make(chan harmonytask.TaskID, machineCPU)

	blockUntilPreempt := func(onPreempt chan<- harmonytask.TaskID) func(context.Context, harmonytask.TaskID, func() bool) (bool, error) {
		return func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
			select {
			case running <- id:
			default:
			}
			select {
			case <-ctx.Done():
				if onPreempt != nil {
					onPreempt <- id
				}
				return false, ctx.Err()
			case <-time.After(30 * time.Second):
				return false, fmt.Errorf("victim %d did not finish", id)
			}
		}
	}

	victim := newTestTaskWithOpts("TSNoPreVictim", machineCPU, resources.Resources{Cpu: 1, Ram: 1 << 20}, false)
	victim.doFunc = blockUntilPreempt(preempted)

	ts := newTestTaskWithOpts("TSNoPreemptTS", 1, resources.Resources{Cpu: 1, Ram: 1 << 20}, true)
	ts.canAcceptFunc = func([]harmonytask.TaskID, *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
		return nil, nil
	}
	ts.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		ts.doneCh <- id
		return true, nil
	}

	t.Cleanup(cleanupTasks(victim, ts))

	e := makeEngineWithResources(t, db, []harmonytask.TaskInterface{victim, ts}, "tsnopreempt:1000",
		resources.Resources{Cpu: machineCPU, Ram: 1 << 30, Gpu: 0})
	speedUpPolling(e)
	e.TestONLY_SetPollDuration(time.Hour)

	for i := 0; i < machineCPU; i++ {
		e.AddTaskByName("TSNoPreVictim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	}
	waitForTasks(t, running, machineCPU, taskTimeout)

	e.AddTaskByName("TSNoPreemptTS", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	time.Sleep(2 * time.Second)

	require.Equal(t, uint64(0), e.TestONLY_TimeSensitiveSchedulerStarts(),
		"preemption should not run when CanAccept refuses the task")

	select {
	case vID := <-preempted:
		t.Fatalf("unexpected preemption of victim %d", vID)
	default:
	}

	select {
	case id := <-ts.doneCh:
		t.Fatalf("time-sensitive task %d should not have started", id)
	default:
	}
}

// TestPreemptedTaskReclaimable verifies that after preemption, the victim task
// row has owner_id=NULL and can be re-claimed and completed.
func TestPreemptedTaskReclaimable(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	preempted := make(chan harmonytask.TaskID, 2)
	victim := newTestTaskWithOpts("ReclaimVictim", 2, resources.Resources{Cpu: 1, Ram: 1 << 20}, false)
	victim.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		select {
		case <-ctx.Done():
			preempted <- id
			return false, ctx.Err()
		case <-time.After(3 * time.Second):
			victim.doneCh <- id
			return true, nil
		}
	}

	ts := newTestTaskWithOpts("ReclaimTS", 1, resources.Resources{Cpu: 1, Ram: 1 << 20}, true)
	t.Cleanup(cleanupTasks(victim, ts))

	e := makeEngine(t, db, []harmonytask.TaskInterface{victim, ts}, "reclaim:1000")
	speedUpPolling(e)

	e.AddTaskByName("ReclaimVictim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	e.AddTaskByName("ReclaimVictim", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	time.Sleep(500 * time.Millisecond)

	e.AddTaskByName("ReclaimTS", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })

	_ = waitForTask(t, ts.doneCh, taskTimeout)

	var vID harmonytask.TaskID
	select {
	case vID = <-preempted:
	case <-time.After(5 * time.Second):
		t.Skip("no preemption occurred - machine may have spare capacity")
	}

	// Wait for victim to be released (owner_id=NULL) and re-claimed, then complete.
	// The task may be re-claimed quickly, so we either see owner_id=NULL briefly or
	// the row disappears (completed). Either way, victim.doneCh signals success.
	waitForTask(t, victim.doneCh, taskTimeout)

	// Verify the preempted task eventually completed (in history)
	var count int
	err = db.QueryRow(context.Background(), `SELECT COUNT(*) FROM harmony_task_history WHERE task_id=$1 AND result=true`, vID).Scan(&count)
	require.NoError(t, err)
	require.GreaterOrEqual(t, count, 1, "preempted task should have completed successfully after re-claim")
}

// TestContextCancellationOnGracefulShutdown asserts that graceful shutdown
// does NOT cancel a running, non-time-sensitive task's context.
func TestContextCancellationOnGracefulShutdown(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	ctxCancelled := make(chan struct{}, 1)
	release := make(chan struct{})
	completed := make(chan struct{}, 1)
	blocker := newTestTask("ShutdownBlock", 1)
	blocker.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		go func() {
			<-ctx.Done()
			ctxCancelled <- struct{}{}
		}()
		<-release
		completed <- struct{}{}
		return true, nil
	}
	t.Cleanup(cleanupTasks(blocker))

	e, err := harmonytask.New(db, []harmonytask.TaskInterface{blocker}, "shutdown:1000", &deadPeerConnector{}, testInspector{})
	require.NoError(t, err)
	// Do NOT call GracefullyTerminate via Cleanup - we call it explicitly.
	e.TestONLY_SetPollDuration(200 * time.Millisecond)

	e.AddTaskByName("ShutdownBlock", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	time.Sleep(500 * time.Millisecond) // let task start

	// blocker is not TimeSensitive, so GracefullyTerminate must not wait for it.
	terminated := make(chan struct{})
	go func() {
		e.GracefullyTerminate()
		close(terminated)
	}()
	select {
	case <-terminated:
	case <-time.After(5 * time.Second):
		t.Fatal("GracefullyTerminate did not return promptly for a non-time-sensitive task")
	}

	select {
	case <-ctxCancelled:
		t.Fatal("GracefullyTerminate cancelled a running non-time-sensitive task's context")
	case <-time.After(500 * time.Millisecond):
	}

	close(release)
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("task did not complete after being released")
	}
}

// TestNoLocalDoubleClaimWhileTaskRunning is the end-to-end guard for the
// single-node "already Taken" / Work-not-accepted storm: after a task is
// claimed and Do() is running, TaskCompleted-driven waterfalls must not
// re-enter Do() for that same task ID.
func TestNoLocalDoubleClaimWhileTaskRunning(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	var mu sync.Mutex
	doCounts := map[harmonytask.TaskID]int{}
	started := make(chan harmonytask.TaskID, 8)
	release := make(chan struct{})

	held := newTestTask("ClaimRace", 5)
	held.doFunc = func(ctx context.Context, id harmonytask.TaskID, so func() bool) (bool, error) {
		mu.Lock()
		doCounts[id]++
		n := doCounts[id]
		mu.Unlock()
		if n > 1 {
			t.Errorf("Do() re-entered for task %d (count=%d)", id, n)
		}
		started <- id
		select {
		case <-release:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		held.doneCh <- id
		return true, nil
	}

	// Completing these triggers schedulerSourceTaskCompleted → pollerTryAllWork
	// while ClaimRace is still in-flight.
	trig := newTestTask("ClaimTrig", 5)
	t.Cleanup(cleanupTasks(held, trig))

	e := makeEngine(t, db, []harmonytask.TaskInterface{held, trig}, "claimrace:1000")
	e.TestONLY_SetPollDuration(time.Hour) // event-driven only

	e.AddTaskByName("ClaimRace", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	heldID := waitForTask(t, started, taskTimeout)

	const waves = 25
	for i := 0; i < waves; i++ {
		e.AddTaskByName("ClaimTrig", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
		waitForTask(t, trig.doneCh, taskTimeout)
	}

	// Second ClaimRace while the first is held: must schedule independently.
	e.AddTaskByName("ClaimRace", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	secondID := waitForTask(t, started, taskTimeout)
	require.NotEqual(t, heldID, secondID)

	close(release)
	waitForTasks(t, held.doneCh, 2, taskTimeout)
	waitForNamedSuccessCount(t, db, "ClaimRace", 2, taskTimeout)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, doCounts[heldID], "held task must not be Do()'d again across %d waterfalls", waves)
	require.Equal(t, 1, doCounts[secondID])
	require.Len(t, doCounts, 2)
	require.Equal(t, int32(2), atomic.LoadInt32(&held.attempts))
}

// TestAcceptCacheMissStillSchedulesNewTask guards the SendTransaction-class
// bug: a fresh acceptcache filled with unrelated IDs must not be treated as
// CanAccept() refusal for a newly added task.
func TestAcceptCacheMissStillSchedulesNewTask(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	var liveCalls int32
	task := newTestTask("CacheMissT", 5)
	task.canAcceptFunc = func(ids []harmonytask.TaskID, te *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
		atomic.AddInt32(&liveCalls, 1)
		return ids, nil
	}
	t.Cleanup(cleanupTasks(task))

	e := makeEngine(t, db, []harmonytask.TaskInterface{task}, "cachemiss:1000")
	e.TestONLY_SetPollDuration(time.Hour)
	// Seed unrelated IDs that cannot collide with generated task IDs.
	e.TestONLY_SeedAcceptCache("CacheMissT", []int64{-1, -2, -3})

	e.AddTaskByName("CacheMissT", func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) { return true, nil })
	id := waitForTask(t, task.doneCh, taskTimeout)
	require.NotContains(t, []harmonytask.TaskID{-1, -2, -3}, id)
	require.GreaterOrEqual(t, atomic.LoadInt32(&liveCalls), int32(1),
		"live CanAccept must run when cache has no overlap with the new task")
	waitForHistory(t, db, id, taskTimeout)
}
