package grpcserver

import (
	"context"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/vaibzvb/InventoryManagment/gen/go/v1"
	"github.com/vaibzvb/InventoryManagment/internal/domain"
	"github.com/vaibzvb/InventoryManagment/internal/order"
)

type OrderServer struct {
	pb.UnimplementedOrderServiceServer
	svc *order.Service
}

func NewOrderServer(svc *order.Service) *OrderServer { return &OrderServer{svc: svc} }

func (s *OrderServer) CreateOrder(ctx context.Context, req *pb.CreateOrderRequest) (*pb.CreateOrderResponse, error) {
	lines, err := fromProtoLines(req.GetLines())
	if err != nil {
		return nil, toGRPC(err)
	}
	o, err := s.svc.CreateOrder(ctx, req.GetIdempotencyKey(), lines)
	if err != nil {
		return nil, toGRPC(err)
	}
	return &pb.CreateOrderResponse{Order: toProtoOrder(o)}, nil
}

func (s *OrderServer) GetOrder(ctx context.Context, req *pb.GetOrderRequest) (*pb.GetOrderResponse, error) {
	o, err := s.svc.GetOrder(ctx, req.GetOrderId())
	if err != nil {
		return nil, toGRPC(err)
	}
	return &pb.GetOrderResponse{Order: toProtoOrder(o)}, nil
}

func (s *OrderServer) AdvanceOrder(ctx context.Context, req *pb.AdvanceOrderRequest) (*pb.AdvanceOrderResponse, error) {
	target := fromProtoState(req.GetTargetState())
	o, err := s.svc.AdvanceOrder(ctx, req.GetOrderId(), target)
	if err != nil {
		return nil, toGRPC(err)
	}
	return &pb.AdvanceOrderResponse{Order: toProtoOrder(o)}, nil
}

func fromProtoLines(in []*pb.OrderLineInput) ([]domain.OrderLine, error) {
	out := make([]domain.OrderLine, 0, len(in))
	for _, l := range in {
		id, err := parseUUID(l.GetProductId())
		if err != nil {
			return nil, domain.ErrInvalidArgument
		}
		out = append(out, domain.OrderLine{ProductID: id, Qty: l.GetQty()})
	}
	return out, nil
}

func toProtoOrder(o *domain.Order) *pb.Order {
	lines := make([]*pb.OrderLine, 0, len(o.Lines))
	for _, l := range o.Lines {
		lines = append(lines, &pb.OrderLine{
			Id:             l.ID.String(),
			ProductId:      l.ProductID.String(),
			Qty:            l.Qty,
			UnitPriceCents: l.UnitPriceCents,
		})
	}
	return &pb.Order{
		Id:             o.ID.String(),
		IdempotencyKey: o.IdempotencyKey,
		State:          toProtoState(o.State),
		TotalCents:     o.TotalCents,
		Lines:          lines,
		CreatedAt:      timestamppb.New(o.CreatedAt),
		UpdatedAt:      timestamppb.New(o.UpdatedAt),
	}
}

func toProtoState(s domain.OrderState) pb.OrderState {
	switch s {
	case domain.StatePending:
		return pb.OrderState_PENDING
	case domain.StatePaid:
		return pb.OrderState_PAID
	case domain.StateShipped:
		return pb.OrderState_SHIPPED
	case domain.StateCancelled:
		return pb.OrderState_CANCELLED
	default:
		return pb.OrderState_ORDER_STATE_UNSPECIFIED
	}
}

func fromProtoState(s pb.OrderState) domain.OrderState {
	switch s {
	case pb.OrderState_PENDING:
		return domain.StatePending
	case pb.OrderState_PAID:
		return domain.StatePaid
	case pb.OrderState_SHIPPED:
		return domain.StateShipped
	case pb.OrderState_CANCELLED:
		return domain.StateCancelled
	default:
		return ""
	}
}
