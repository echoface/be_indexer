package util

// DistinctString removes duplicates while preserving first-seen order. Stable
// ordering keeps encoder output (and therefore built segment bytes) deterministic
// for the same input. For 0 or 1 elements it returns vs directly with zero allocations.
func DistinctString(vs []string) []string {
	if len(vs) <= 1 {
		return vs
	}
	if len(vs) == 2 {
		if vs[0] == vs[1] {
			return vs[:1]
		}
		return vs
	}
	seen := make(map[string]struct{}, len(vs))
	res := make([]string, 0, len(vs))
	for _, v := range vs {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		res = append(res, v)
	}
	return res
}
