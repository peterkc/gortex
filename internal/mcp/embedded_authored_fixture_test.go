package mcp

import (
	"github.com/zzet/gortex/internal/persistence"
	"testing"
)

// Positive fixtures explicitly inject their owner. Production library and
// embedded construction has no implicit service.
func attachTestAuthoredOwner(t *testing.T, s *Server) {
	t.Helper()
	if s.authoredOwner != nil {
		return
	}
	owner := persistence.NewAuthoredService(t.TempDir())
	s.authoredOwner = owner
	t.Cleanup(func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	})
}
