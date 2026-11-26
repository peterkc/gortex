//go:build !unix

package resolver

import "errors"

func diagnosticPageFaults() (int64, int64, error) {
	return 0, 0, errors.New("diagnostic process page faults require Unix")
}
