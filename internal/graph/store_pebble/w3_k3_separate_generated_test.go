// Disposable Run 1 test-only descriptor boundary. Not Product code.
package store_pebble

import (
    "flag"
    "fmt"
    "os"
    "path/filepath"
    "strings"
    "testing"

    "github.com/stretchr/testify/require"
)

// Empty generated is reserved for existing in-process v6 fixture calls.
// Both receipt entrypoints require a nonempty separately bound directory.
func w3K3GeneratedArmDir(input, arm, generated string) (string, error) {
    if generated == "" { return input, nil }
    if filepath.Base(generated) != arm || !filepath.IsAbs(generated) || filepath.Clean(generated) != generated {
        return "", fmt.Errorf("foreign generated arm directory")
    }
    resolved, err := filepath.EvalSymlinks(generated)
    if err != nil || resolved != generated {
        return "", fmt.Errorf("missing or aliased generated arm directory")
    }
    st, err := os.Stat(generated)
    if err != nil || !st.IsDir() {
        return "", fmt.Errorf("invalid generated arm directory")
    }
    // Product arm directories are siblings inside the authenticated scope;
    // neither generated arm nor its parent may be in that scope.
    scope := filepath.Dir(input)
    rel, err := filepath.Rel(scope, generated)
    if err != nil || rel == ".." || !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
        return "", fmt.Errorf("generated directory overlaps sealed scope")
    }
    return generated, nil
}

var w3K3GeneratedRoot = flag.String("w3-k3-generated-root", "", "independent trusted scratch parent")

func w3K3GeneratedDescriptor(path, generated, name string) error {
    if generated == "" || *w3K3GeneratedRoot == "" || filepath.Dir(generated) != *w3K3GeneratedRoot || filepath.Join(generated, name) != path {
        return fmt.Errorf("missing or foreign generated descriptor path")
    }
    resolved, err := filepath.EvalSymlinks(path)
    if err != nil || resolved != path {
        return fmt.Errorf("missing or aliased generated descriptor")
    }
    return nil
}

func TestW3K3SeparateGeneratedDescriptors(t *testing.T) {
    parent, err := filepath.EvalSymlinks(t.TempDir())
    require.NoError(t, err)
    for _, arm := range []string{"PRODUCT", "PRODUCT-1"} {
        t.Run(arm, func(t *testing.T) {
            generated := filepath.Join(parent,arm)
            require.NoError(t,os.Mkdir(generated,0700))
            fixture := w3K3ProjectionBuildFixture(t,arm,"published-relations",false)
            projection := fixture.seal(t,fixture.good)
            owner := w3K3ProjectionFixtureInput(t,generated,"published-relations-qualified-edge-owners.ndjson",nil)
            projection.GeneratedDir, projection.Owners = generated,&owner
            got, err := w3K3ProjectionCheck(projection)
            require.NoError(t,err)
            require.Zero(t,got.Owners)
            require.NotZero(t,got.Families["N"])
            sf := w3K3SpringBaseFixture(false)
            spring := sf.write(t,arm)
            raw, err := os.ReadFile(spring.Qualified.Path)
            require.NoError(t,err)
            spring.GeneratedDir = generated
            spring.Qualified = w3K3ProjectionFixtureInput(t,generated,"qualified-spring-cohort.ndjson",raw)
            springGot, err := w3K3SpringCheck(spring)
            require.NoError(t,err)
            require.True(t,springGot.FixtureOnly)
            require.False(t,springGot.ServingCredit)
            // Keep the producer paths intact while moving only generated inputs.
            wrongArm := "PRODUCT-1"
            if arm == wrongArm { wrongArm = "PRODUCT" }
            wrong := projection
            wrong.GeneratedDir = filepath.Join(parent,wrongArm)
            _,err = w3K3ProjectionCheck(wrong)
            require.ErrorContains(t,err,"foreign generated arm directory")
            wrongSpring := spring
            wrongSpring.GeneratedDir = filepath.Dir(spring.AfterMain.Logical.Path)
            _,err = w3K3SpringCheck(wrongSpring)
            require.ErrorContains(t,err,"overlaps sealed scope")
            alias := filepath.Join(parent,"alias-"+arm)
            require.NoError(t,os.Mkdir(alias,0700))
            alias = filepath.Join(alias,arm)
            require.NoError(t,os.Symlink(generated,alias))
            wrong.GeneratedDir=alias
            _,err=w3K3ProjectionCheck(wrong)
            require.ErrorContains(t,err,"aliased generated arm directory")
            stale := projection
            stale.Logical.SHA = strings.Repeat("0",64)
            _,err=w3K3ProjectionCheck(stale)
            require.ErrorContains(t,err,"sealed input digest")
            require.NoError(t,os.WriteFile(owner.Path,[]byte("changed\n"),0600))
            _,err=w3K3ProjectionCheck(projection)
            require.ErrorContains(t,err,"sealed input size")
        })
    }
}
