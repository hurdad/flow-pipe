package service

import (
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hurdad/flow-pipe/api/internal/store"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
)

// invalidArgument wraps a request validation failure as InvalidArgument.
func invalidArgument(err error) error {
	return status.Error(codes.InvalidArgument, err.Error())
}

// toStatus maps the store's sentinel errors to gRPC codes, which the HTTP
// gateway in turn maps to 404 (NotFound), 409 (Aborted) and 400
// (InvalidArgument). Anything else is returned unchanged (Unknown / 500).
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err // already carries a code
	}
	var vErr *validate.Error
	switch {
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, store.ErrConflict):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, store.ErrInvalidName), errors.As(err, &vErr):
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return err
}
