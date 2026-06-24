// Package httpgateway exposes the gRPC services as a REST API via
// grpc-gateway. The routes come from the google.api.http annotations on
// the .proto files; nothing is hand-routed.
package httpgateway

import (
	"context"
	"net/http"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"

	pb "github.com/vaibzvb/InventoryManagment/gen/go/v1"
)

// New returns an http.Handler that proxies REST → in-process gRPC server on
// grpcAddr. Using a real loopback dial (rather than direct in-process) lets
// the gateway emit the same metrics and interceptors as external callers.
func New(ctx context.Context, grpcAddr string) (http.Handler, error) {
	// EmitUnpopulated: emit fields even at their proto3 default value.
	// Without this, `Ok: false` in a ReserveStockResponse is DROPPED from
	// the JSON — clients can't tell "failure" from "missing field" and
	// will count an INSUFFICIENT_STOCK response as a success. With it, the
	// API contract becomes unambiguous: every field documented in the
	// proto is present in every response.
	mux := runtime.NewServeMux(
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
			MarshalOptions: protojson.MarshalOptions{
				EmitUnpopulated: true,
				UseProtoNames:   false, // keep camelCase JSON field names
			},
			UnmarshalOptions: protojson.UnmarshalOptions{
				DiscardUnknown: true,
			},
		}),
	)
	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	if err := pb.RegisterInventoryServiceHandler(ctx, mux, conn); err != nil {
		return nil, err
	}
	if err := pb.RegisterOrderServiceHandler(ctx, mux, conn); err != nil {
		return nil, err
	}
	return mux, nil
}
