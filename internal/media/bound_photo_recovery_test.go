//go:build linux || darwin

package media

import (
	"context"
	"errors"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestPhotoRecoveryQuarantineZeroValueNeverInvokesProvider(t *testing.T) {
	for _, guard := range []*BoundPhotoRecoveryQuarantine{nil, {}} {
		if err := guard.CheckPhotoRecoveryPin(t.Context(), mediaerasurejournal.RestorePin{}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("zero-value guard did not reject pin", err)
		}
		if err := guard.WithPhotoRecoveryQuarantine(t.Context(), mediaerasurejournal.RestorePin{}, "", func(context.Context) error {
			t.Fatal("zero-value guard invoked provider")
			return nil
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("zero-value guard did not reject apply", err)
		}
	}
}
