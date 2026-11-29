package forkcismoke

import (
	"os"
	"path/filepath"
	"testing"
)

// Throwaway fixtures for a fork-test workflow smoke run; never merged.

func TestSmokeAlwaysFails(t *testing.T) {
	t.Run("sub_case", func(t *testing.T) {
		if got, want := 1+1, 3; got != want {
			t.Fatalf("got %d, want %d", got, want)
		}
	})
}

// Fails on the first run in a job and passes on the rerun.
func TestSmokeFailsOnce(t *testing.T) {
	marker := filepath.Join(os.TempDir(), "forkcismoke-fails-once")
	if _, err := os.Stat(marker); err != nil {
		_ = os.WriteFile(marker, nil, 0o600)
		t.Fatal("first run fails on purpose")
	}
}

func TestSmokeSkipped(t *testing.T) {
	t.Skip("smoke: an added skip")
}

func TestSmokePasses(t *testing.T) {}
