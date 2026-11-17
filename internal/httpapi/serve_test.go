package httpapi_test

import (
	"context"
	"errors"
	"testing"

	"instant-suggest/internal/httpapi"
)

func TestServeAll(t *testing.T) {
	t.Parallel()

	errBind := errors.New("bind failed")
	// waitForCancel is a server that runs cleanly until told to stop.
	waitForCancel := func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	}

	tests := map[string]struct {
		cancelParent bool
		servers      []func(context.Context) error
		wantErr      error
	}{
		"parent cancel stops all cleanly": {
			cancelParent: true,
			servers:      []func(context.Context) error{waitForCancel, waitForCancel},
		},
		"one failing stops the rest": {
			servers: []func(context.Context) error{
				waitForCancel,
				func(context.Context) error { return errBind },
			},
			wantErr: errBind,
		},
		"one returning nil stops the rest": {
			servers: []func(context.Context) error{
				waitForCancel,
				func(context.Context) error { return nil },
			},
		},
		"no servers": {},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelParent {
				cancel()
			}

			err := httpapi.ServeAll(ctx, tc.servers...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ServeAll() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestServeAllJoinsErrors(t *testing.T) {
	t.Parallel()

	errA, errB := errors.New("a"), errors.New("b")
	err := httpapi.ServeAll(t.Context(),
		func(context.Context) error { return errA },
		func(context.Context) error { return errB },
	)
	if !errors.Is(err, errA) || !errors.Is(err, errB) {
		t.Fatalf("ServeAll() error = %v, want both %v and %v", err, errA, errB)
	}
}
