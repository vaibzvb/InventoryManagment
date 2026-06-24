package order

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/vaibzvb/InventoryManagment/internal/domain"
)

func TestStateMachine_AllowedTransitions(t *testing.T) {
	allowed := []struct{ from, to domain.OrderState }{
		{domain.StatePending, domain.StatePaid},
		{domain.StatePending, domain.StateCancelled},
		{domain.StatePaid, domain.StateShipped},
		{domain.StatePaid, domain.StateCancelled},
	}
	for _, tc := range allowed {
		d := CanTransition(tc.from, tc.to)
		require.True(t, d.Allowed(), "expected %s→%s allowed", tc.from, tc.to)
		require.False(t, d.NoOp())
	}
}

func TestStateMachine_SameStateIsNoOp(t *testing.T) {
	for _, s := range []domain.OrderState{
		domain.StatePending, domain.StatePaid, domain.StateShipped, domain.StateCancelled,
	} {
		d := CanTransition(s, s)
		require.True(t, d.Allowed(), "same-state must be allowed for %s", s)
		require.True(t, d.NoOp(), "same-state must be a no-op for %s", s)
	}
}

func TestStateMachine_IllegalTransitionsRejected(t *testing.T) {
	illegal := []struct{ from, to domain.OrderState }{
		{domain.StatePending, domain.StateShipped},   // can't skip PAID
		{domain.StatePaid, domain.StatePending},      // can't regress
		{domain.StateShipped, domain.StatePending},   // terminal
		{domain.StateShipped, domain.StateCancelled}, // terminal (no refund in this scope)
		{domain.StateCancelled, domain.StatePaid},    // terminal
		{domain.StateCancelled, domain.StateShipped}, // terminal
	}
	for _, tc := range illegal {
		d := CanTransition(tc.from, tc.to)
		require.False(t, d.Allowed(), "expected %s→%s illegal", tc.from, tc.to)
	}
}

func TestStateMachine_InvalidStatesRejected(t *testing.T) {
	require.False(t, CanTransition("", domain.StatePaid).Allowed())
	require.False(t, CanTransition(domain.StatePending, "BOGUS").Allowed())
}
