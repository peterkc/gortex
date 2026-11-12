package resolver

func closeNativeLSPHandle(spool *deferredLSPSpool) error { spool.closed = true; return nil }
func readNativeLSPCounts(spool *deferredLSPSpool, total, carried *int) error {
	*total = 0
	if carried != nil {
		*carried = 0
	}
	iterator := spool.iterator(nil)
	for {
		records, done, err := iterator.next(64)
		if err != nil {
			return err
		}
		for _, record := range records {
			*total++
			if carried != nil && record.carried {
				*carried++
			}
		}
		if done {
			return nil
		}
	}
}
