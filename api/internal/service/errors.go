package service

import (
	"context"
	"errors"
	"log/slog"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hurdad/flow-pipe/api/internal/store"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
)

// invalidArgument wraps a request validation failure as InvalidArgument.
func invalidArgument(err error) error {
	return status.Error(codes.InvalidArgument, err.Error())
}

// codedError is implemented by etcd's rpctypes.EtcdError; the etcd client
// reports other server-side failures as gRPC status errors.
type codedError interface {
	error
	Code() codes.Code
}

// toStatus maps a store error to a gRPC status, which the HTTP gateway in
// turn maps to an HTTP code: NotFound 404, AlreadyExists/Aborted 409,
// FailedPrecondition 400 (gateway default), InvalidArgument 400, Unavailable
// 503, DeadlineExceeded 504, Canceled 499.
//
// The store's own errors carry messages written for the caller. Anything
// else comes from etcd or the client library: its code is kept only when it
// says something actionable (unavailable, timed out, cancelled), and its
// message — endpoints, internal key names — is logged here and replaced by a
// generic one so it does not leak to clients.
func toStatus(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var vErr *validate.Error
	switch {
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, store.ErrAlreadyExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, store.ErrConflict):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, store.ErrFailedPrecondition):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, store.ErrInvalidName), errors.Is(err, store.ErrInvalidArgument), errors.As(err, &vErr):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "request deadline exceeded")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "request canceled")
	case errors.Is(err, clientv3.ErrNoAvailableEndpoints):
		return unavailable(ctx, err)
	}

	code := codes.Unknown
	var coded codedError
	if errors.As(err, &coded) {
		code = coded.Code()
	} else if st, ok := status.FromError(err); ok {
		code = st.Code()
	}
	switch code {
	// etcd reports "no leader", timeouts waiting for consensus and
	// unreachable members as Unavailable.
	case codes.Unavailable:
		return unavailable(ctx, err)
	case codes.DeadlineExceeded:
		return status.Error(codes.DeadlineExceeded, "request deadline exceeded")
	case codes.Canceled:
		return status.Error(codes.Canceled, "request canceled")
	}

	slog.ErrorContext(ctx, "internal error", slog.Any("error", err))
	return status.Error(codes.Internal, "internal error")
}

// unavailable logs the detail and returns a generic Unavailable status, which
// clients may retry.
func unavailable(ctx context.Context, err error) error {
	slog.WarnContext(ctx, "storage unavailable", slog.Any("error", err))
	return status.Error(codes.Unavailable, "storage unavailable")
}
