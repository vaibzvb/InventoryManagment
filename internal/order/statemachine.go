package order

import "github.com/vaibzvb/InventoryManagment/internal/domain"

// The order state machine.
//
//   PENDING ───► PAID ───► SHIPPED
//      │           │
//      └─► CANCELLED ◄─┘
//
// Rules:
//
//  1. Each non-terminal state has a small, explicitly-enumerated set of
//     legal forward transitions. SHIPPED and CANCELLED are terminal — no
//     transitions out (refund/return is a separate process out of scope).
//
//  2. Applying a transition to the same state is a NO-OP, not an error.
//     This is what makes AdvanceOrder idempotent at the protocol level:
//     a retried "mark as paid" after the network swallowed our 200 should
//     succeed quietly, not error.
//
//  3. Anything else (skipping states, regressing, transitioning out of a
//     terminal state) is ErrIllegalTransition. This is a permanent client
//     error, not a transient one — clients should not retry it.
//
// The table is encoded as a map[from]set[to] so adding a new state requires
// touching exactly this file plus the SQL CHECK constraint on orders.state.
// Keep them in sync.
var allowedTransitions = map[domain.OrderState]map[domain.OrderState]struct{}{
	domain.StatePending: {
		domain.StatePaid:      {},
		domain.StateCancelled: {},
	},
	domain.StatePaid: {
		domain.StateShipped:   {},
		domain.StateCancelled: {},
	},
	// Terminal states have no outbound transitions; they map to a nil/empty set.
	domain.StateShipped:   {},
	domain.StateCancelled: {},
}

// TransitionDecision is the result of asking the state machine "may I go
// from current to target?". noop=true means "you're already there, do nothing".
type TransitionDecision struct {
	allowed bool
	noop    bool
}

func (d TransitionDecision) Allowed() bool { return d.allowed }
func (d TransitionDecision) NoOp() bool    { return d.noop }

// CanTransition is the pure, side-effect-free guard. Call this BEFORE you
// touch the DB; the caller is responsible for serialising concurrent
// AdvanceOrder calls (we use SELECT ... FOR UPDATE for that).
func CanTransition(current, target domain.OrderState) TransitionDecision {
	if !current.Valid() || !target.Valid() {
		return TransitionDecision{allowed: false}
	}
	if current == target {
		// Idempotent no-op: caller should commit nothing and return the
		// current order as-is.
		return TransitionDecision{allowed: true, noop: true}
	}
	if _, ok := allowedTransitions[current][target]; ok {
		return TransitionDecision{allowed: true, noop: false}
	}
	return TransitionDecision{allowed: false}
}
