package dreambench

// RecallAtK returns the fraction of gold keys present in the first k ranked
// keys. It returns 0 when gold is empty.
func RecallAtK(ranked, gold []string, k int) float64 {
	if len(gold) == 0 {
		return 0
	}
	if k > len(ranked) {
		k = len(ranked)
	}
	top := map[string]bool{}
	for _, key := range ranked[:k] {
		top[key] = true
	}
	hits := 0
	for _, g := range gold {
		if top[g] {
			hits++
		}
	}
	return float64(hits) / float64(len(gold))
}

// MRRAtK returns the reciprocal rank of the first gold key within the first
// k ranked keys, or 0 when none appears.
func MRRAtK(ranked, gold []string, k int) float64 {
	for i, key := range ranked {
		if i >= k {
			break
		}
		if contains(gold, key) {
			return 1 / float64(i+1)
		}
	}
	return 0
}

// PackRecall returns the fraction of gold keys present anywhere in the pack.
func PackRecall(pack, gold []string) float64 {
	return RecallAtK(pack, gold, len(pack))
}

// PackPrecision returns the fraction of pack items that map to a gold key.
// ok is false when the pack is empty and precision is undefined.
func PackPrecision(pack, gold []string) (precision float64, ok bool) {
	if len(pack) == 0 {
		return 0, false
	}
	hits := 0
	for _, key := range pack {
		if contains(gold, key) {
			hits++
		}
	}
	return float64(hits) / float64(len(pack)), true
}

// CurrentFirst reports whether a gold key appears in the first k ranked keys
// and ranks above every stale key. Stale keys may be absent.
func CurrentFirst(ranked, gold, stale []string, k int) bool {
	for i, key := range ranked {
		if i >= k {
			return false
		}
		if contains(stale, key) {
			return false
		}
		if contains(gold, key) {
			return true
		}
	}
	return false
}

// AnyIn reports whether any of keys appears in list.
func AnyIn(list, keys []string) bool {
	for _, k := range keys {
		if contains(list, k) {
			return true
		}
	}
	return false
}

func contains(list []string, key string) bool {
	for _, v := range list {
		if v == key {
			return true
		}
	}
	return false
}

func boolFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
