package harmonytask

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/samber/lo"

	"github.com/filecoin-project/curio/harmony/resources"
)

// schedulerEvent is the message type flowing through the scheduler channel.
// Every scheduling decision is triggered by an event. The Source field
// determines how the scheduler updates its internal state before attempting
// work. Events are lightweight value types — heavy data (DB results,
// pre-computed CanAccept results) is attached only to DB poll events.
type schedulerEvent struct {
	TaskID
	TaskType   string
	Source     schedulerSource
	PeerID     int64 // set for peer-originated events; used for resource-reservation tie-breaking
	Retries    int
	PostedTime time.Time // for new-task events; FIFO within a task type
	UpdateTime time.Time // for retries; zero means time.Now() at handle time

	Success bool // for schedulerSourceTaskCompleted: true = done, false = cancelled/failed

	// DBTasks is populated only for schedulerSourceDBPoll events. It contains
	// the complete snapshot of unowned tasks from the DB, keyed by task type.
	// This replaces the scheduler's in-memory available task map, ensuring
	// stale entries (claimed by others, deleted) are garbage-collected.
	DBTasks    map[string][]task
	Acceptance *acceptResult
}

// schedulerSource identifies the origin of a scheduler event. Each source
// triggers different state-management logic in the scheduler event loop:
//   - Added/PeerNewTask: add to available tasks, trigger scheduling
//   - TaskStarted/PeerStarted: remove from available tasks
//   - TaskCompleted: trigger scheduling (freed resources may allow new work)
//   - DBPoll: wholesale replacement of the available task map
type schedulerSource byte

const (
	schedulerSourceAdded         schedulerSource = iota // this node added a task via AddTaskByName
	schedulerSourcePeerNewTask                          // a peer notified us about a new task
	schedulerSourcePeerStarted                          // a peer claimed and started a task
	schedulerSourceTaskCompleted                        // a local task goroutine finished (success or failure)
	schedulerSourceTaskStarted                          // a local task goroutine began execution
	schedulerSourceDBPoll                               // background poller delivered fresh DB state
	schedulerSourceInitialPoll
	schedulerSourceStartTimeSensitive
	schedulerSourceAcceptResult
	schedulerSourcePreemptDone
)

func taskFromSchedulerEvent(event schedulerEvent) task {
	pt := event.PostedTime
	if pt.IsZero() {
		pt = time.Now()
	}
	ut := event.UpdateTime
	if ut.IsZero() {
		ut = time.Now()
	}
	return task{ID: event.TaskID, UpdateTime: ut, PostedTime: pt, Retries: event.Retries}
}

// chokePoint caps the number of task IDs held in memory per task type.
// Beyond this limit, the scheduler enters "choked" mode: it works with
// whatever IDs it has and relies on the next DB poll to fetch more.
// This prevents unbounded memory growth when thousands of tasks queue up
// (e.g., during bulk sector onboarding).
const chokePoint = 1000

// taskSchedule tracks the available (unowned) tasks of a single type
// within the scheduler's in-memory state. Accessed only from the scheduler
// goroutine, so no locking is needed.
type taskSchedule struct {
	hasID  map[TaskID]task
	choked bool // true for when this list is uncomfortably long for RAM.
}

// startScheduler starts machine cleanup, DB discovery, and the scheduler.
// Acceptance workers run independently of discovery and serial admission.
func (e *TaskEngine) startScheduler() {
	// Goroutine 1: periodic dead-machine cleanup
	go func() {
		for {
			select {
			case <-e.cfg.ctx.Done():
				log.Infof("scheduler stopped")
				return
			case <-time.After(cleanupFrequency):
				resources.CleanupMachines(e.cfg.ctx, e.cfg.db)
			}
		}
	}()
	// Goroutine 2: background DB poller.
	// Checks node flags (cordon/restart) and delivers a complete task snapshot.
	go func() {
		timer := time.NewTimer(0) // fire immediately for initial poll
		defer timer.Stop()
		for {
			select {
			case <-e.cfg.ctx.Done():
				return
			case <-timer.C:
				posted := time.Now()
				dbTasks := e.pollAllTaskTypes()

				if schedulable, err := e.checkNodeFlags(); err != nil {
					log.Errorw("failed to check node flags", "error", err)
				} else {
					e.atomics.yieldBackground.Store(!schedulable)
				}

				select {
				case e.schedulerChannel <- schedulerEvent{
					Source:     schedulerSourceDBPoll,
					DBTasks:    dbTasks,
					PostedTime: posted,
				}:
				case <-e.cfg.ctx.Done():
					return
				}

				// Self-heal the poll rate: if we degraded to pollFrequently
				// because peers were unreachable at startup, restore to
				// pollRarely once peering is healthy again.
				if e.atomics.pollDuration.Load().(time.Duration) == pollFrequently && e.peering.HasPeers() {
					log.Infow("peering restored, switching to rare polling")
					e.atomics.pollDuration.Store(pollRarely)
				}

				timer.Reset(e.atomics.pollDuration.Load().(time.Duration))
			}
		}
	}()
	go e.runScheduler()
}

func (e *TaskEngine) runScheduler() {
	bundleCollector, bundleSleep := bundler()

	// availableTasks is the scheduler's authoritative view of unowned work.
	// Populated by DB polls and incrementally updated by events.
	// Only accessed from this goroutine — no locks needed.
	availableTasks := map[string]*taskSchedule{}
	for _, h := range e.handlers {
		availableTasks[h.Name] = &taskSchedule{hasID: make(map[TaskID]task)}
	}
	ee := eventEmitter{schedulerChannel: e.schedulerChannel, availableTasks: availableTasks}
	tryStartNow := func(taskName string) {
		if err := e.tryStartTask(taskName, taskSourceLocal{availableTasks}, ee); err != nil {
			log.Errorw("failed to try start task", "taskType", taskName, "error", err)
		}
	}
	ts := taskSourceLocal{availableTasks}

	for {
		select {
		case <-e.cfg.ctx.Done():
			log.Infof("scheduler stopped")
			return

		case event := <-e.schedulerChannel:
			switch event.Source {

			case schedulerSourceDBPoll:
				// Replace the entire available-tasks map with the DB snapshot.
				// This garbage-collects stale entries (tasks claimed/deleted by
				// others). Always re-enter the waterfall afterward: RetryWait
				// may have elapsed for existing IDs, CanAccept cache was
				// refreshed, and IAmBored must run when capacity remains with
				// no claimable work (not only when new IDs appear).
				for taskName, tasks := range event.DBTasks {
					sched := availableTasks[taskName]
					if sched == nil {
						continue
					}
					newHas := lo.Associate(tasks, func(t task) (TaskID, task) {
						return t.ID, t
					})
					availableTasks[taskName] = mergeDBpoll(sched, newHas, event.PostedTime, len(tasks) >= chokePoint)
					e.taskMap[taskName].accept.Refresh()
				}

				if err := e.pollerTryAllWork(ts, ee); err != nil {
					log.Errorw("failed tryAllWork", "error", err)
				}

			case schedulerSourceAdded:
				// Local task addition: insert into available set, broadcast to peers.
				// TimeSensitive tasks (e.g., WindowPost) skip bundling for
				// immediate scheduling.
				if _, ok := availableTasks[event.TaskType]; ok {
					availableTasks[event.TaskType].hasID[event.TaskID] = taskFromSchedulerEvent(event)
					if h := e.taskMap[event.TaskType]; h != nil && h.TimeSensitive {
						if err := e.tryStartTask(event.TaskType, ts, ee); err != nil {
							log.Errorw("failed tryAllWork", "error", err)
						}
					} else {
						bundleCollector(event.TaskType)
					}
				}
				pt := event.PostedTime
				if pt.IsZero() {
					pt = time.Now()
				}
				e.peering.TellNewTask(event.TaskType, event.TaskID, event.Retries, pt, event.UpdateTime)
			case schedulerSourcePeerNewTask:
				// A peer added a task. Insert into our available set (if we
				// handle this type) and schedule. Respects chokePoint to
				// bound memory.
				t, ok := availableTasks[event.TaskType]
				if !ok {
					continue
				}
				if len(t.hasID) >= chokePoint {
					t.choked = true
					continue
				}
				t.hasID[event.TaskID] = taskFromSchedulerEvent(event)
				if h := e.taskMap[event.TaskType]; h != nil && h.TimeSensitive {
					if err := e.tryStartTask(event.TaskType, ts, ee); err != nil {
						log.Errorw("failed tryAllWork", "error", err)
					}
				} else {
					bundleCollector(event.TaskType)
				}

			case schedulerSourceTaskStarted:
				// Peer notify (+ idempotent local delete; NoteClaimed usually
				// already cleared the ID on the claim path).
				if avail := availableTasks[event.TaskType]; avail != nil {
					delete(avail.hasID, event.TaskID)
				}
				e.peering.TellOthers(messageTypeStarted, event.TaskType, event.TaskID)

			case schedulerSourcePeerStarted:
				// A peer started a task. Remove from our available set so we
				// don't try to claim it.
				avail, ok := availableTasks[event.TaskType]
				if !ok {
					continue
				}
				delete(avail.hasID, event.TaskID)
			case schedulerSourceTaskCompleted:
				// A local task finished (success or failure). Freed resources
				// may allow previously blocked work to start.
				if h := e.taskMap[event.TaskType]; h != nil {
					h.accept.Refresh()
				}
				if err := e.pollerTryAllWork(ts, ee); err != nil {
					log.Errorw("failed tryAllWork", "error", err)
				}
			case schedulerSourceAcceptResult:
				h := e.taskMap[event.TaskType]
				h.awaitingCanAcceptResult = false
				h.storeAcceptance(*event.Acceptance)
				tryStartNow(event.TaskType)
			case schedulerSourcePreemptDone:
				h := e.taskMap[event.TaskType]
				delete(h.preempting, event.TaskID)
				tasks := ts.GetTasks(event.TaskType)
				h.requestUncachedAcceptance(lo.Map(tasks, func(t task, _ int) TaskID { return t.ID }))
			case schedulerSourceStartTimeSensitive:
				h := e.taskMap[event.TaskType]
				if h == nil {
					continue
				}
				t, available := availableTasks[event.TaskType].hasID[event.TaskID]
				if !available {
					continue
				}
				accepted, ready := h.resolveAcceptedIDs([]TaskID{event.TaskID})
				if !ready || len(accepted) == 0 {
					continue
				}
				if capacity, err := h.AssertMachineHasCapacity(); err == nil && capacity > 0 {
					h.considerWork(workSourcePreempt, []task{t}, ee)
					continue
				}
				plan := e.computePreemptionPlan(h.Cost)
				if plan == nil {
					log.Debugw("preemption plan no longer viable", "task", event.TaskType, "taskID", event.TaskID)
					continue
				}
				e.executePreemption(plan)
				h.considerWork(workSourcePreempt, []task{t}, ee)
				e.atomics.Count_TimeSensitivePreempt.Add(1)
			case schedulerSourceInitialPoll:
				if err := e.pollerTryAllWork(ts, ee); err != nil {
					log.Errorw("failed tryAllWork", "error", err)
				}
			default:
				log.Errorw("unknown scheduler source", "source", event.Source)
			}
		case taskName := <-bundleSleep:
			tryStartNow(taskName)
		case <-time.After(idleTryInterval):
			// Quiet-period tick: IAmBored only. Does not claim known work
			// or query the DB — discovery/claims stay on events + the rare
			// background poller. Per-task passcall.Every throttles work.
			e.invokeIAmBored()
		}
	}
}

// taskSource abstracts where the scheduler gets its list of available tasks.
// The local implementation reads from the in-memory map; a DB-backed
// implementation could be used for fallback scenarios.
type taskSource interface {
	GetTasks(taskName string) []task
}

func (e *TaskEngine) tryStartTask(taskName string, taskSource taskSource, eventEmitter eventEmitter) error {
	h := e.taskMap[taskName]
	if h != nil && h.TimeSensitive {
		// When the machine is already full, free room by preempting cheaper
		// non-time-sensitive work. When there is capacity, fall through to the
		// waterfall below so the task starts immediately (oldestFirstSeq orders
		// time-sensitive types first); otherwise a lone time-sensitive task on
		// an idle node would wait for the next fallback poll before starting.
		cap, capErr := h.AssertMachineHasCapacity()
		if cap == 0 || capErr != nil {
			if tasks := taskSource.GetTasks(taskName); len(tasks) > 0 {
				ids := make([]TaskID, 0, len(tasks))
				for _, t := range tasks {
					if h.RetryWait == nil || t.Retries == 0 || time.Since(t.UpdateTime) > h.RetryWait(t.Retries) {
						ids = append(ids, t.ID)
					}
				}
				accepted, ready := h.resolveAcceptedIDs(ids)
				if ready {
					if h.preempting == nil {
						h.preempting = make(map[TaskID]struct{})
					}
					for _, id := range accepted {
						if _, pending := h.preempting[id]; pending {
							continue
						}
						h.preempting[id] = struct{}{}
						go e.preemptForTimeSensitive(h, id)
					}
					h.requestUncachedAcceptance(ids)
				}
			}
			return nil
		}
	}
	err := e.pollerTryAllWork(taskSource, eventEmitter)
	if err != nil {
		log.Errorw("failed to try waterfall", "error", err)
		return err
	}

	return nil
}

// taskSourceLocal serves tasks from the scheduler's in-memory available-tasks
// map. GetTasks returns tasks sorted by posted time (FIFO within the type).
type taskSourceLocal struct {
	availableTasks map[string]*taskSchedule
}

func (t taskSourceLocal) GetTasks(taskName string) []task {
	taskObject := t.availableTasks[taskName]
	tasks := make([]task, 0, len(taskObject.hasID))
	for _, tk := range taskObject.hasID {
		tasks = append(tasks, tk)
	}
	if len(tasks) == 0 {
		return tasks
	}
	sort.Slice(tasks, func(i, j int) bool {
		return taskLessByPostedTime(tasks[i], tasks[j])
	})
	return tasks
}

// eventEmitter is the feedback channel from task goroutines back to the
// scheduler. Because task goroutines run concurrently with the scheduler,
// they cannot modify the scheduler's in-memory state directly. Instead,
// they emit events that the scheduler processes on its own thread.
//
// Emits are called from other threads, so they must not mutate availableTasks
// directly — only the scheduler goroutine may. NoteClaimed is the exception:
// it runs on the scheduler thread from considerWork before task goroutines
// start, so clearing the local available set is race-free. TaskStarted events
// still notify peers (and idempotently re-delete).
type eventEmitter struct {
	schedulerChannel chan schedulerEvent
	availableTasks   map[string]*taskSchedule // nil outside the scheduler loop
}

// NoteClaimed removes claimed IDs from the in-memory available set immediately
// so a subsequent waterfall in the same process cannot re-claim them.
func (ee eventEmitter) NoteClaimed(taskName string, ids []TaskID) {
	if ee.availableTasks == nil || len(ids) == 0 {
		return
	}
	avail := ee.availableTasks[taskName]
	if avail == nil {
		return
	}
	for _, id := range ids {
		delete(avail.hasID, id)
	}
}

func (ee eventEmitter) EmitTaskStarted(taskName string, taskID TaskID) {
	ee.schedulerChannel <- schedulerEvent{
		TaskID:   taskID,
		TaskType: taskName,
		Source:   schedulerSourceTaskStarted,
	}
}

func (ee eventEmitter) EmitTaskNew(taskName string, task task) {
	ee.schedulerChannel <- schedulerEvent{
		TaskID:     task.ID,
		TaskType:   taskName,
		Source:     schedulerSourceAdded,
		Retries:    task.Retries,
		PostedTime: task.PostedTime,
		UpdateTime: task.UpdateTime,
	}
}
func (ee eventEmitter) EmitTaskCompleted(taskName string, success bool) {
	ee.schedulerChannel <- schedulerEvent{
		TaskType: taskName,
		Source:   schedulerSourceTaskCompleted,
		Success:  success,
	}
}

// expects single-threaded caller of

// pollAllTaskTypes queries the DB for all unowned tasks across all registered
// task types in a single round-trip. This is the only DB read in the
// scheduling hot path, and it runs on the background poller goroutine — never
// on the scheduler thread.
//
// Returns nil on error so the scheduler preserves its existing in-memory state
// and reservations rather than replacing them with an empty/partial snapshot.
// Tasks beyond chokePoint per type are dropped to bound memory. The rows are
// read oldest first, so the dropped tasks are the newest: a type with more
// than chokePoint tasks queued still runs its oldest task next.
func (e *TaskEngine) pollAllTaskTypes() map[string][]task {
	var rows []struct {
		ID         TaskID    `db:"id"`
		Name       string    `db:"name"`
		UpdateTime time.Time `db:"update_time"`
		PostedTime time.Time `db:"posted_time"`
		Retries    int       `db:"retries"`
	}
	names := make([]string, len(e.handlers))
	for i, h := range e.handlers {
		names[i] = h.Name
	}
	err := e.cfg.db.Select(context.Background(), &rows,
		`SELECT id, name, update_time, posted_time, retries FROM harmony_task
		WHERE owner_id IS NULL AND name = ANY($1)
		ORDER BY posted_time, id`, names)
	if err != nil {
		log.Errorw("failed to poll tasks from db", "error", err)
		return nil
	}

	result := make(map[string][]task, len(e.handlers))
	for _, h := range e.handlers {
		result[h.Name] = nil
	}
	for _, r := range rows {
		if _, ok := result[r.Name]; !ok {
			continue
		}
		if len(result[r.Name]) >= chokePoint {
			continue
		}
		result[r.Name] = append(result[r.Name], task{
			ID:         r.ID,
			UpdateTime: r.UpdateTime,
			PostedTime: r.PostedTime,
			Retries:    r.Retries,
		})
	}
	return result
}

// bundleCollectionTimeout is the quiet period the bundler waits before firing.
// When a burst of events arrives (e.g., 50 tasks added in rapid succession),
// the bundler resets this timer on each event. Once 10ms passes with no new
// events for a task type, it fires a single scheduling attempt that considers
// all accumulated tasks at once. This dramatically reduces redundant
// CanAccept + DB claim round-trips during batch operations.
const bundleCollectionTimeout = time.Millisecond * 10

// bundler creates a coalescing timer system for non-TimeSensitive events.
// The returned bundler func is called from the scheduler thread to register
// an event; the returned channel fires when the quiet period expires.
//
// Thread safety: the bundler func is called from the scheduler goroutine
// (single-threaded), but the AfterFunc callbacks access the timers map
// concurrently, hence the mutex.
//
// The whole check-and-(reset|create) is done under the lock, closing the
// window where a callback could delete a timer between the map read and the
// Reset (which, with a manual <-t.C goroutine, would lose the wake). Using
// time.AfterFunc means a Reset on an already-fired timer simply re-runs the
// callback, and the callback only deletes its own entry, so the worst case is
// a harmless duplicate wake (pollerTryAllWork is idempotent) — never a lost one.
func bundler() (bundler func(string), bundleSleep <-chan string) {
	timers := make(map[string]*time.Timer)
	timerMx := sync.Mutex{}
	output := make(chan string)
	return func(taskType string) {
		timerMx.Lock()
		defer timerMx.Unlock()
		if t, ok := timers[taskType]; ok {
			t.Reset(bundleCollectionTimeout)
			return
		}
		var t *time.Timer
		t = time.AfterFunc(bundleCollectionTimeout, func() {
			timerMx.Lock()
			if timers[taskType] == t {
				delete(timers, taskType)
			}
			timerMx.Unlock()
			output <- taskType
		})
		timers[taskType] = t
	}, output
}

// taskLessByPostedTime defines FIFO order for the same task type: older posted_time first; unknown
// posted_time (zero) is treated as newest so DB-backed ordering wins once polled.
func taskLessByPostedTime(a, b task) bool {
	aUnk := a.PostedTime.IsZero()
	bUnk := b.PostedTime.IsZero()
	switch {
	case aUnk && bUnk:
		return a.ID < b.ID
	case aUnk:
		return false
	case bUnk:
		return true
	case a.PostedTime.Equal(b.PostedTime):
		return a.ID < b.ID
	default:
		return a.PostedTime.Before(b.PostedTime)
	}
}

func mergeDBpoll(old *taskSchedule, poll map[TaskID]task, posted time.Time, choked bool) *taskSchedule {
	out := &taskSchedule{
		hasID:  make(map[TaskID]task),
		choked: choked,
	}
	for k, v := range poll {
		out.hasID[k] = v
	}
	if old != nil {
		for k, v := range old.hasID {
			if v.UpdateTime.Before(posted) {
				continue
			}
			out.hasID[k] = v
		}
	}
	return out
}
