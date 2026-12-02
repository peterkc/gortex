// W3 C5 read of the physical prefix counts used by Pebble rank.
package store_pebble

func (s *Snapshot) W3C5PrefixCounts(prefixes []string) (map[string]int64, error) {
	counts := make(map[string]int64, len(prefixes))
	for _, prefix := range prefixes {
		count, err := point(s, searchKey("prefix-df", prefix), func(raw []byte) (int64, error) {
			c := recordCursor{buf: raw}
			count, id := c.integer(), c.integer()
			if err := c.finish(); err != nil {
				return 0, err
			}
			if count <= 0 || id <= 0 {
				return 0, invalid("C5 search prefix statistics")
			}
			return int64(count), nil
		})
		if err != nil {
			return nil, err
		}
		counts[prefix] = count
	}
	return counts, nil
}
