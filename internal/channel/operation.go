package channel

import "sync"

type channelOperationLock struct {
	mu    sync.Mutex
	users int
}

// lockOperation acquires the shared shutdown gate and the lifecycle lock for
// id, and returns the function that releases both.
func (m *Manager) lockOperation(id string) (unlock func()) {
	m.operationGate.RLock()
	m.operationLocksMu.Lock()
	op := m.operationLocks[id]
	if op == nil {
		op = &channelOperationLock{}
		m.operationLocks[id] = op
	}
	op.users++
	m.operationLocksMu.Unlock()
	op.mu.Lock()
	return func() {
		op.mu.Unlock()
		m.operationLocksMu.Lock()
		op.users--
		if op.users == 0 {
			delete(m.operationLocks, id)
		}
		m.operationLocksMu.Unlock()
		m.operationGate.RUnlock()
	}
}

// opKind is what an operation does to its channel. It is the input of the
// conflict table: a rule about what may run beside an Export is a row of
// exportConflict, not an inline check in the operation.
type opKind int

const (
	opStart opKind = iota
	// opStop ends a channel's runtime and leaves its stored settings as
	// they are: Manager.Stop, which only tests call.
	opStop
	// opStopChannel is the operator's stop (Manager.StopChannel): the runtime
	// ends and the store says the channel is not to run.
	opStopChannel
	// opEdit changes the channel's settings or keys. An edit that turns out
	// to need a restart escalates to opRestart once it knows.
	opEdit
	opRestart
	opDelete
	opExport
)

// exportConflict is the table of what an Export of the channel means for an
// operation. busy is whether the channel has a queued or running Export. A
// restart would swap the media the Export reads, so it is refused, and so is
// the operator's stop, which would fail the Export as channel_stopped; a
// delete ends the Exports with the channel, so it cancels them.
func exportConflict(kind opKind, busy bool) (cancelExports bool, err error) {
	switch {
	case (kind == opRestart || kind == opStopChannel) && busy:
		return false, ErrExportActive
	case kind == opDelete:
		return true, nil
	}
	return false, nil
}

// operation is one admitted lifecycle operation: it holds id's operation lock
// and the shutdown gate until end.
type operation struct {
	m      *Manager
	id     string
	unlock func()
}

// admit takes id's operation lock and checks kind against the Exports of the
// channel. A refused operation holds nothing.
func (m *Manager) admit(id string, kind opKind) (*operation, error) {
	op := &operation{m: m, id: id, unlock: m.lockOperation(id)}
	if err := op.escalate(kind); err != nil {
		op.unlock()
		return nil, err
	}
	return op, nil
}

// escalate checks kind against the Exports again while the lock is still
// held, for an operation that learns only part way through that it is
// something heavier than it was admitted as. It takes no other lock.
func (o *operation) escalate(kind opKind) error {
	cancel, err := exportConflict(kind, o.m.exports.Busy(o.id))
	if err != nil {
		return err
	}
	if cancel {
		o.m.exports.CancelChannel(o.id)
	}
	return nil
}

// end releases the operation lock and the shutdown gate.
func (o *operation) end() { o.unlock() }
