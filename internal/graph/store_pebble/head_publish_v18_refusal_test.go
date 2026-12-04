package store_pebble

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHeadPublishV18RejectsInvalidStageTables(t *testing.T) {
	cases := []struct {
		name        string
		files       []string
		relativeDir bool
		profile     Profile
		reason      string
	}{
		{name: "non_base_name", files: []string{filepath.Join("nested", "table.sst")}, reason: "publication table name"},
		{name: "dot_name", files: []string{"."}, reason: "publication table name"},
		{name: "wrong_extension", files: []string{"table.txt"}, reason: "publication table name"},
		{name: "duplicate_name", files: []string{"table.sst", "table.sst"}, reason: "repeated table in one publication"},
		{name: "not_regular", files: []string{"folder.sst"}, reason: "publication table is not a regular file"},
		{name: "relative_directory", relativeDir: true, reason: "invalid stage table directory"},
		{name: "profile_mismatch", profile: DefaultProfile, reason: "publication profile differs from head"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, err := OpenHead(filepath.Join(t.TempDir(), "head"), testHeadIncarnation, FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, h.Close()) })

			dir := t.TempDir()
			// Ordinary test files only; there are no ingestible SSTs in this fixture.
			const contents = "synthetic placeholder"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "table.sst"), []byte(contents), 0o600))
			require.NoError(t, os.Mkdir(filepath.Join(dir, "folder.sst"), 0o700))
			input := StageTables{
				Dir:         dir,
				Files:       tc.files,
				Incarnation: testHeadIncarnation,
				Witness: Witness{
					Input:   HeadDigest{1},
					Recipe:  HeadDigest{2},
					Stage:   StageManifest,
					Profile: FullProfile,
				},
			}
			if tc.relativeDir {
				t.Chdir(filepath.Dir(dir))
				input.Dir = filepath.Base(dir)
			}
			if tc.profile != "" {
				input.Witness.Profile = tc.profile
			}

			digest, err := h.PublishStage(t.Context(), input)
			require.ErrorIs(t, err, errInvalidRecord)
			require.ErrorContains(t, err, tc.reason)
			require.Equal(t, HeadDigest{}, digest)
			_, err = stageRead(t, h).Publication()
			require.ErrorIs(t, err, ErrNotPublished)

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 2)
			require.Equal(t, "folder.sst", entries[0].Name())
			require.True(t, entries[0].IsDir())
			require.Equal(t, "table.sst", entries[1].Name())
			require.True(t, entries[1].Type().IsRegular())
			got, err := os.ReadFile(filepath.Join(dir, "table.sst"))
			require.NoError(t, err)
			require.Equal(t, contents, string(got))
		})
	}
}
