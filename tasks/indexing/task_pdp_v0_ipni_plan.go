package indexing

import (
	"context"
	"time"

	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/lib/ipniplan"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

// ipniPlanInterval is the pause between runs while pieces remain to be planned.
const ipniPlanInterval = 10 * time.Second

// PDPV0IPNIPlanTask writes the IPNI ad plan for pieces that predate the plan
// table. It runs from start-up until none are left, then disables itself in the
// database, so a cluster that has finished stops checking. Pieces placed or
// indexed after that are planned as they arrive.
type PDPV0IPNIPlanTask struct {
	db *harmonydb.DB
	hs *hashfolder.Cluster
}

// FUTURE: This is a "run once" migration task. Remove it once every deployment has run it.
func NewPDPV0IPNIPlanTask(db *harmonydb.DB, hs *hashfolder.Cluster) *PDPV0IPNIPlanTask {
	return &PDPV0IPNIPlanTask{db: db, hs: hs}
}

func (T *PDPV0IPNIPlanTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	if !stillOwned() {
		return false, nil
	}
	complete, err := ipniplan.RecordMissingIPNIPlans(ctx, T.db, T.hs)
	if err != nil {
		return false, err
	}
	if !complete {
		// The singleton adder schedules the next run.
		return true, nil
	}
	if err := harmonytask.DisableSingleton(ctx, T.db, tasknames.PDPv0_IPNIPlan, "every piece has an IPNI ad plan"); err != nil {
		return false, xerrors.Errorf("disabling completed IPNI plan task: %w", err)
	}
	ilog.Infow("every piece has an IPNI ad plan; disabling PDPv0_IPNIPlan")
	return true, nil
}

func (T *PDPV0IPNIPlanTask) CanAccept(ids []harmonytask.TaskID, _ *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (T *PDPV0IPNIPlanTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Name: tasknames.PDPv0_IPNIPlan,
		Max:  taskhelp.Max(1),
		Cost: resources.Resources{
			Cpu: 0,
			Ram: 64 << 20,
			Gpu: 0,
		},
		MaxFailures: 3,
		IAmBored:    harmonytask.SingletonTaskAdder(ipniPlanInterval, T),
		CanDisable:  true,
	}
}

func (T *PDPV0IPNIPlanTask) Adder(_ harmonytask.AddTaskFunc) {}

var (
	_                           = harmonytask.Reg(&PDPV0IPNIPlanTask{})
	_ harmonytask.TaskInterface = &PDPV0IPNIPlanTask{}
)
