package common

import (
	"context"
	"errors"
	"sync"

	"github.com/bytedance/gopkg/util/gopool"
)

var (
	ErrMaintenanceInProgress = errors.New("Database restoration is in progress. Try again later.")
	ErrMaintenanceEpoch      = errors.New("maintenance generation does not match")
	ErrMaintenanceBusy       = errors.New("database work has not drained")
	BusinessWork             = NewWorkGate()
)

type MaintenancePhase string

const (
	MaintenanceOpen     MaintenancePhase = "open"
	MaintenanceDraining MaintenancePhase = "draining"
	MaintenanceFrozen   MaintenancePhase = "frozen"
)

type MaintenanceStatus struct {
	Epoch          uint64           `json:"epoch"`
	Phase          MaintenancePhase `json:"phase"`
	ActiveWork     int              `json:"active_work"`
	ActiveDatabase int              `json:"active_database"`
}

// WorkGate fences one process. The coordinator must persist its generation and
// collect every member's acknowledgement; an in-memory gate is not a cluster lock.
type WorkGate struct {
	mu      sync.Mutex
	status  MaintenanceStatus
	changed chan struct{}
}

type workContextKey struct{}
type maintenanceContextKey struct{}
type workLease struct {
	gate  *WorkGate
	epoch uint64
	ended bool
}
type maintenanceAccess struct {
	gate  *WorkGate
	epoch uint64
}

func NewWorkGate() *WorkGate {
	return &WorkGate{status: MaintenanceStatus{Phase: MaintenanceOpen}, changed: make(chan struct{})}
}

func (gate *WorkGate) signalLocked() {
	close(gate.changed)
	gate.changed = make(chan struct{})
}

func (gate *WorkGate) Status() MaintenanceStatus {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.status
}

// Begin admits a new root operation, or a child of an operation already in ctx.
// A child must be registered before its parent releases its own lease.
func (gate *WorkGate) Begin(ctx context.Context) (context.Context, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	parent, _ := ctx.Value(workContextKey{}).(*workLease)
	if parent != nil && parent.gate == gate {
		if parent.ended || gate.status.Phase == MaintenanceFrozen {
			return ctx, nil, ErrMaintenanceInProgress
		}
	} else if gate.status.Phase != MaintenanceOpen {
		return ctx, nil, ErrMaintenanceInProgress
	}
	lease := &workLease{gate: gate, epoch: gate.status.Epoch}
	gate.status.ActiveWork++
	return context.WithValue(ctx, workContextKey{}, lease), lease.done, nil
}

func (lease *workLease) done() {
	gate := lease.gate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if lease.ended {
		return
	}
	lease.ended = true
	gate.status.ActiveWork--
	gate.signalLocked()
}

// BeginContinuation registers legacy asynchronous leaf work whose model API
// does not carry context. Only call it while an admitted operation is executing,
// before dispatching the goroutine. Periodic roots must use Begin instead.
func (gate *WorkGate) BeginContinuation() (func(), error) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.status.Phase == MaintenanceFrozen || (gate.status.Phase == MaintenanceDraining && gate.status.ActiveWork == 0) {
		return nil, ErrMaintenanceInProgress
	}
	lease := &workLease{gate: gate, epoch: gate.status.Epoch}
	gate.status.ActiveWork++
	return lease.done, nil
}

func (gate *WorkGate) Pause(epoch uint64) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if epoch < gate.status.Epoch || epoch == 0 {
		return ErrMaintenanceEpoch
	}
	if gate.status.Phase == MaintenanceOpen && epoch == gate.status.Epoch {
		return ErrMaintenanceEpoch
	}
	if gate.status.Phase != MaintenanceOpen {
		if epoch == gate.status.Epoch {
			return nil
		}
		return ErrMaintenanceEpoch
	}
	// Existing operation leases retain their admission generation. Pause does
	// not invalidate them: they must finish, including their required children.
	gate.status.Epoch = epoch
	gate.status.Phase = MaintenanceDraining
	gate.signalLocked()
	return nil
}

func (gate *WorkGate) Drain(ctx context.Context, epoch uint64) error {
	for {
		gate.mu.Lock()
		if gate.status.Epoch != epoch || gate.status.Phase == MaintenanceOpen {
			gate.mu.Unlock()
			return ErrMaintenanceEpoch
		}
		if gate.status.ActiveWork == 0 && gate.status.ActiveDatabase == 0 {
			gate.mu.Unlock()
			return nil
		}
		changed := gate.changed
		gate.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (gate *WorkGate) Freeze(epoch uint64) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.status.Epoch != epoch || gate.status.Phase == MaintenanceOpen {
		return ErrMaintenanceEpoch
	}
	if gate.status.ActiveWork != 0 || gate.status.ActiveDatabase != 0 {
		return ErrMaintenanceBusy
	}
	gate.status.Phase = MaintenanceFrozen
	gate.signalLocked()
	return nil
}

// HoldOnStartup must run before migrations or background work when a durable
// marker says this node has not yet been released by the coordinator.
func (gate *WorkGate) HoldOnStartup(epoch uint64) error {
	if err := gate.Pause(epoch); err != nil {
		return err
	}
	return gate.Freeze(epoch)
}

func (gate *WorkGate) Resume(epoch uint64) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.status.Epoch != epoch {
		return ErrMaintenanceEpoch
	}
	gate.status.Phase = MaintenanceOpen
	gate.signalLocked()
	return nil
}

// MaintenanceContext is for the coordinator's bounded flush/restore/validation
// operations, never for a request-controlled context or a background retry.
func (gate *WorkGate) MaintenanceContext(ctx context.Context, epoch uint64) (context.Context, error) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if epoch != gate.status.Epoch || gate.status.Phase == MaintenanceOpen {
		return ctx, ErrMaintenanceEpoch
	}
	return context.WithValue(ctx, maintenanceContextKey{}, maintenanceAccess{gate, epoch}), nil
}

func (gate *WorkGate) BeginDatabase(ctx context.Context) (func(), error) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	access, _ := ctx.Value(maintenanceContextKey{}).(maintenanceAccess)
	if gate.status.Phase == MaintenanceFrozen && (access.gate != gate || access.epoch != gate.status.Epoch) {
		return nil, ErrMaintenanceInProgress
	}
	gate.status.ActiveDatabase++
	var once sync.Once
	return func() {
		once.Do(func() {
			gate.mu.Lock()
			defer gate.mu.Unlock()
			gate.status.ActiveDatabase--
			gate.signalLocked()
		})
	}, nil
}

// RunBackgroundWork skips a periodic root while restoration is draining.
func RunBackgroundWork(work func()) bool {
	_, done, err := BusinessWork.Begin(context.Background())
	if err != nil {
		return false
	}
	defer done()
	work()
	return true
}

func MaintenanceContext(ctx context.Context) context.Context {
	status := BusinessWork.Status()
	if status.Phase == MaintenanceOpen {
		return ctx
	}
	privileged, err := BusinessWork.MaintenanceContext(ctx, status.Epoch)
	if err != nil {
		return ctx
	}
	return privileged
}

// GoBusinessWork registers finite asynchronous continuation work before launch.
// Do not use it for a process-lifetime ticker or worker loop.
func GoBusinessWork(work func()) bool {
	done, err := BusinessWork.BeginContinuation()
	if err != nil {
		return false
	}
	gopool.Go(func() { defer done(); work() })
	return true
}
