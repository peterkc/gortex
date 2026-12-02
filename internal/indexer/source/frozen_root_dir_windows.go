package source

import "os"

func openRootFrozenDir(root *os.Root, name string) (*os.File, error) {
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	// Open the listing handle from the held directory, not its pathname.
	return dir.Open(".")
}
