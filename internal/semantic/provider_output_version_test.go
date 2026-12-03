package semantic

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type versionedMockProvider struct {
	*mockProvider
	version int
}

func (p *versionedMockProvider) OutputVersion() int { return p.version }

// Given a versioned and an unversioned provider, when the manager lists output
// versions, then only the versioned one appears, with its languages.
func TestManagerProviderOutputVersions(t *testing.T) {
	m := NewManager(Config{Enabled: true}, zap.NewNop())
	t.Cleanup(func() { _ = m.Close() })
	m.RegisterProvider(&mockProvider{name: "plain", languages: []string{"python"}, available: true})
	m.RegisterProvider(&versionedMockProvider{mockProvider: &mockProvider{name: "go-types", languages: []string{"go"}, available: true}, version: 3})
	require.Equal(t, []ProviderOutputVersion{{Provider: "go-types", Languages: []string{"go"}, Version: 3}}, m.ProviderOutputVersions())
}
