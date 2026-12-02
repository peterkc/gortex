// Disposable R53 P1 observer gate. No Product behavior change.
package indexer

import "os"

func w3R53P1ProductEnabled() bool {
	return os.Getenv("W3_R53_P1") == "1" && os.Getenv("W3_PRODUCT_CHILD") == "1" &&
		os.Getenv("W3_CORPUS") == "gortex-r53-minicorpus" && os.Getenv("W3_SCOPE") == "supported"
}
