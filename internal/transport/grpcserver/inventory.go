// Package grpcserver adapts the domain services to the generated gRPC
// servers. The translation layer is intentionally thin: convert proto ↔
// domain, map sentinel errors to gRPC codes + ErrorDetail. All business
// logic lives in internal/inventory and internal/order.
package grpcserver

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/vaibzvb/InventoryManagment/gen/go/v1"
	"github.com/vaibzvb/InventoryManagment/internal/domain"
	"github.com/vaibzvb/InventoryManagment/internal/inventory"
)

type InventoryServer struct {
	pb.UnimplementedInventoryServiceServer
	svc *inventory.Service
}

func NewInventoryServer(svc *inventory.Service) *InventoryServer { return &InventoryServer{svc: svc} }

func (s *InventoryServer) GetProduct(ctx context.Context, req *pb.GetProductRequest) (*pb.GetProductResponse, error) {
	p, err := s.svc.GetProduct(ctx, req.GetProductId())
	if err != nil {
		return nil, toGRPC(err)
	}
	return &pb.GetProductResponse{Product: toProtoProduct(p)}, nil
}

func (s *InventoryServer) ListProducts(ctx context.Context, req *pb.ListProductsRequest) (*pb.ListProductsResponse, error) {
	ps, err := s.svc.ListProducts(ctx, req.GetLimit(), req.GetOffset())
	if err != nil {
		return nil, toGRPC(err)
	}
	out := make([]*pb.Product, 0, len(ps))
	for i := range ps {
		out = append(out, toProtoProduct(&ps[i]))
	}
	return &pb.ListProductsResponse{Products: out}, nil
}

func (s *InventoryServer) CreateProduct(ctx context.Context, req *pb.CreateProductRequest) (*pb.CreateProductResponse, error) {
	p, err := s.svc.CreateProduct(ctx, req.GetSku(), req.GetName(), req.GetPriceCents(), req.GetInitialStock())
	if err != nil {
		return nil, toGRPC(err)
	}
	return &pb.CreateProductResponse{Product: toProtoProduct(p)}, nil
}

func (s *InventoryServer) ReserveStock(ctx context.Context, req *pb.ReserveStockRequest) (*pb.ReserveStockResponse, error) {
	items, err := fromProtoItems(req.GetItems())
	if err != nil {
		return nil, toGRPC(err)
	}
	if err := s.svc.ReserveStock(ctx, items); err != nil {
		// We return a structured ErrorDetail in the response body for the
		// "expected failure" cases (insufficient/contended) so clients can
		// switch on a stable code without parsing gRPC status messages.
		// True infrastructure errors (DB down) still surface as gRPC errors.
		if code, ok := businessErrorCode(err); ok {
			return &pb.ReserveStockResponse{Ok: false, Error: &pb.ErrorDetail{Code: code, Message: err.Error()}}, nil
		}
		return nil, toGRPC(err)
	}
	return &pb.ReserveStockResponse{Ok: true}, nil
}

func (s *InventoryServer) ReleaseStock(ctx context.Context, req *pb.ReleaseStockRequest) (*pb.ReleaseStockResponse, error) {
	items, err := fromProtoItems(req.GetItems())
	if err != nil {
		return nil, toGRPC(err)
	}
	if err := s.svc.ReleaseStock(ctx, items); err != nil {
		if code, ok := businessErrorCode(err); ok {
			return &pb.ReleaseStockResponse{Ok: false, Error: &pb.ErrorDetail{Code: code, Message: err.Error()}}, nil
		}
		return nil, toGRPC(err)
	}
	return &pb.ReleaseStockResponse{Ok: true}, nil
}

func toProtoProduct(p *domain.Product) *pb.Product {
	return &pb.Product{
		Id:         p.ID.String(),
		Sku:        p.SKU,
		Name:       p.Name,
		PriceCents: p.PriceCents,
		Stock:      p.Stock,
		UpdatedAt:  timestamppb.New(p.UpdatedAt),
	}
}

func fromProtoItems(in []*pb.StockItem) ([]domain.StockItem, error) {
	out := make([]domain.StockItem, 0, len(in))
	for _, it := range in {
		id, err := parseUUID(it.GetProductId())
		if err != nil {
			return nil, domain.ErrInvalidArgument
		}
		out = append(out, domain.StockItem{ProductID: id, Quantity: it.GetQuantity()})
	}
	return out, nil
}

// toGRPC maps domain sentinel errors to gRPC status codes.
func toGRPC(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, domain.ErrInvalidArgument):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrIllegalTransition):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, domain.ErrIdempotencyConflict):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, domain.ErrInsufficientStock):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, domain.ErrContended):
		return status.Error(codes.Aborted, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// businessErrorCode returns the stable error-code string for the "expected
// failure" cases that we surface in response bodies rather than as gRPC
// errors. Used by ReserveStock so callers can distinguish a sold-out item
// from a network issue without parsing strings.
func businessErrorCode(err error) (string, bool) {
	switch {
	case errors.Is(err, domain.ErrInsufficientStock):
		return "INSUFFICIENT_STOCK", true
	case errors.Is(err, domain.ErrContended):
		return "CONTENDED", true
	case errors.Is(err, domain.ErrInvalidArgument):
		return "INVALID_ARGUMENT", true
	default:
		return "", false
	}
}
