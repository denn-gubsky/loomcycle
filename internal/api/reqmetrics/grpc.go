package reqmetrics

import (
	"context"
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
)

// UnaryInterceptor counts every unary call. Chain it outside the recover
// interceptor, so a panic is counted as the Internal it answers.
func UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)
		lcotel.RecordGRPCRequest(context.WithoutCancel(ctx), info.FullMethod, grpcCode(ctx, err).String())
		return resp, err
	}
}

// StreamInterceptor counts every streaming call, when its stream ends.
func StreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		err := handler(srv, ss)
		ctx := ss.Context()
		lcotel.RecordGRPCRequest(context.WithoutCancel(ctx), info.FullMethod, grpcCode(ctx, err).String())
		return err
	}
}

// grpcCode is the code grpc-go answers err with, except that a call whose
// caller left is Canceled whatever the handler made of it.
func grpcCode(ctx context.Context, err error) codes.Code {
	st, ok := status.FromError(err)
	if !ok {
		st = status.FromContextError(err)
	}
	switch st.Code() {
	case codes.Internal, codes.Unknown, codes.Unavailable, codes.DataLoss:
		if errors.Is(ctx.Err(), context.Canceled) {
			return codes.Canceled
		}
	}
	return st.Code()
}
