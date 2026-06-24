// Package domain holds the pure business types and errors. It has no
// dependencies on pgx, gRPC, Redis, or any transport — this is what an
// interview-style "clean architecture" diagram puts at the center.
package domain

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

type Product struct {
	ID         uuid.UUID
	SKU        string
	Name       string
	PriceCents int64
	Stock      int32
	Version    int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type StockItem struct {
	ProductID uuid.UUID
	Quantity  int32
}

type OrderState string

const (
	StatePending   OrderState = "PENDING"
	StatePaid      OrderState = "PAID"
	StateShipped   OrderState = "SHIPPED"
	StateCancelled OrderState = "CANCELLED"
)

func (s OrderState) Valid() bool {
	switch s {
	case StatePending, StatePaid, StateShipped, StateCancelled:
		return true
	}
	return false
}

type OrderLine struct {
	ID             uuid.UUID
	OrderID        uuid.UUID
	ProductID      uuid.UUID
	Qty            int32
	UnitPriceCents int64
}

type Order struct {
	ID             uuid.UUID
	IdempotencyKey string
	BodyHash       string
	State          OrderState
	TotalCents     int64
	Lines          []OrderLine
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Sentinel errors. Transport layers translate these into gRPC codes /
// ErrorDetail.code strings; services and tests compare against them with
// errors.Is. Stable error identity is what makes the API contract testable.
var (
	ErrNotFound            = errors.New("not found")
	ErrInsufficientStock   = errors.New("insufficient stock")
	ErrContended           = errors.New("inventory contention exceeded retry budget")
	ErrIllegalTransition   = errors.New("illegal state transition")
	ErrIdempotencyConflict = errors.New("idempotency key reused with different payload")
	ErrInvalidArgument     = errors.New("invalid argument")
)
