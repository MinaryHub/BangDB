package engine

// sortStable sorts s and keeps the order of equal elements. It is a merge
// sort: unlike sort.SliceStable it needs memory for half of the elements,
// but it moves each of them only O(log n) times. Sorted input takes n calls
// of less.
func sortStable[T any](s []T, less func(a, b T) bool) {
	const block = 12 // sorted by insertion
	for lo := 0; lo < len(s); lo += block {
		hi := min(lo+block, len(s))
		for i := lo + 1; i < hi; i++ {
			v, j := s[i], i
			for ; j > lo && less(v, s[j-1]); j-- {
				s[j] = s[j-1]
			}
			s[j] = v
		}
	}
	var tmp []T
	for n := block; n < len(s); n *= 2 {
		for lo := 0; lo+n < len(s); lo += 2 * n {
			mid, hi := lo+n, min(lo+2*n, len(s))
			if !less(s[mid], s[mid-1]) {
				continue
			}
			// Merge the left half, moved to tmp, with the right one.
			tmp = append(tmp[:0], s[lo:mid]...)
			i, j, k := 0, mid, lo
			for i < len(tmp) && j < hi {
				if less(s[j], tmp[i]) {
					s[k] = s[j]
					j++
				} else {
					s[k] = tmp[i]
					i++
				}
				k++
			}
			copy(s[k:], tmp[i:])
		}
	}
}
