package util

// DistinctString removes duplicates while preserving first-seen order. Stable
// ordering keeps encoder output (and therefore built segment bytes) deterministic
// for the same input. For <= 2 elements it clips capacity so caller appends
// cannot overwrite the input backing array, keeping zero heap allocations.
func DistinctString(vs []string) []string {
	if len(vs) == 0 {
		return vs
	}
	if len(vs) == 1 {
		return vs[:1:1]
	}
	if len(vs) == 2 {
		if vs[0] == vs[1] {
			return vs[:1:1]
		}
		return vs[:2:2]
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
