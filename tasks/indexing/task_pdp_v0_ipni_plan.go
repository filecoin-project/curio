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

// ipniPlanInterval is the pause between sweeps while pieces that predate the
// plan table remain. A failed write leaves ipni_plan_epoch at 0 for the next one.
const ipniPlanInterval = 10 * time.Minute

// PDPV0IPNIPlanTask writes the IPNI ad plan for pieces that predate the plan
// table. It keeps sweeping until none are left, then disables itself. A piece
// placed or indexed after that is planned as it arrives.
type PDPV0IPNIPlanTask struct {
	db    *harmonydb.DB
	hs    *hashfolder.Cluster
	sweep ipniplan.PlanSweep
}

func NewPDPV0IPNIPlanTask(db *harmonydb.DB, hs *hashfolder.Cluster) *PDPV0IPNIPlanTask {
	return &PDPV0IPNIPlanTask{db: db, hs: hs}
}

func (T *PDPV0IPNIPlanTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	if !stillOwned() {
		return false, nil
	}
	complete, err := T.sweep.Run(ctx, T.db, T.hs)
	if err != nil {
		return false, err
	}
	if !complete {
		// A piece that fails stays unplanned. The adder schedules the next sweep.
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
