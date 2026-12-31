package inst

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

type gtidInterval struct{ first, last int64 }

// gtidRanges is a GTID set as numbers, so that sets can be compared without asking a MySQL server.
// Keys are "uuid" or, for tagged GTIDs (MySQL 8.3 and later), "uuid:tag". Intervals are sorted and never touch.
type gtidRanges map[string][]gtidInterval

func parseGtidRanges(set string) (gtidRanges, error) {
	parsed, err := NewOracleGtidSet(strings.ToLower(set))
	if err != nil {
		return nil, err
	}
	ranges := gtidRanges{}
	add := func(key string, intervals []string) error {
		for _, token := range intervals {
			bounds := strings.SplitN(token, "-", 2)
			first, err := strconv.ParseInt(bounds[0], 10, 64)
			if err != nil {
				return err
			}
			last := first
			if len(bounds) == 2 {
				if last, err = strconv.ParseInt(bounds[1], 10, 64); err != nil {
					return err
				}
			}
			// MySQL never uses math.MaxInt64 (it is its GNO_END), and without it, last+1 cannot overflow
			if last < first || last == math.MaxInt64 {
				return fmt.Errorf("invalid GTID interval %s:%s", key, token)
			}
			ranges[key] = append(ranges[key], gtidInterval{first, last})
		}
		ranges[key] = mergeGtidIntervals(ranges[key])
		return nil
	}
	for _, entry := range parsed.GtidEntries {
		if entry.DefaultIv != "" {
			if err := add(entry.UUID, strings.Split(entry.DefaultIv, ":")); err != nil {
				return nil, err
			}
		}
		for _, tagged := range entry.TaggedIv {
			if err := add(entry.UUID+":"+tagged.Tag, tagged.Interval); err != nil {
				return nil, err
			}
		}
	}
	return ranges, nil
}

// mergeGtidIntervals sorts intervals, and joins those that overlap or follow one another
func mergeGtidIntervals(intervals []gtidInterval) (merged []gtidInterval) {
	sorted := append([]gtidInterval{}, intervals...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].first < sorted[j].first })
	for _, interval := range sorted {
		if n := len(merged); n > 0 && interval.first <= merged[n-1].last+1 {
			if interval.last > merged[n-1].last {
				merged[n-1].last = interval.last
			}
			continue
		}
		merged = append(merged, interval)
	}
	return merged
}

func (set gtidRanges) union(other gtidRanges) gtidRanges {
	result := gtidRanges{}
	for _, ranges := range []gtidRanges{set, other} {
		for key, intervals := range ranges {
			result[key] = mergeGtidIntervals(append(append([]gtidInterval{}, result[key]...), intervals...))
		}
	}
	return result
}

// difference returns what is in this set and not in the other
func (set gtidRanges) difference(other gtidRanges) gtidRanges {
	result := gtidRanges{}
	for key, intervals := range set {
		var left []gtidInterval
		removals := other[key]
		for _, interval := range intervals {
			// Both sides are sorted, so what ends before this interval doesn't matter for the next ones either
			for len(removals) > 0 && removals[0].last < interval.first {
				removals = removals[1:]
			}
			for _, removed := range removals {
				if removed.first > interval.last {
					break
				}
				if removed.first > interval.first {
					left = append(left, gtidInterval{interval.first, removed.first - 1})
				}
				interval.first = removed.last + 1
			}
			if interval.first <= interval.last {
				left = append(left, interval)
			}
		}
		if len(left) > 0 {
			result[key] = left
		}
	}
	return result
}

// withoutUUID leaves out the transactions that originate from the given server, tagged ones included
func (set gtidRanges) withoutUUID(uuid string) gtidRanges {
	uuid = strings.ToLower(uuid)
	result := gtidRanges{}
	for key, intervals := range set {
		if key != uuid && !strings.HasPrefix(key, uuid+":") {
			result[key] = intervals
		}
	}
	return result
}

// intersection returns what is in both sets
func (set gtidRanges) intersection(other gtidRanges) gtidRanges {
	return set.difference(set.difference(other))
}

// ofServers keeps only transactions that originate from the given servers, tagged ones included
func (set gtidRanges) ofServers(uuids map[string]bool) gtidRanges {
	result := gtidRanges{}
	for key, intervals := range set {
		if uuids[gtidServerUUID(key)] {
			result[key] = intervals
		}
	}
	return result
}

// gtidServerUUID returns the UUID in a key of gtidRanges, without the tag
func gtidServerUUID(key string) string { return strings.SplitN(key, ":", 2)[0] }

// isSubsetOf tells whether the other set has everything that is in this set
func (set gtidRanges) isSubsetOf(other gtidRanges) bool { return set.difference(other).isEmpty() }

func (set gtidRanges) isEmpty() bool { return len(set) == 0 }

func (set gtidRanges) String() string {
	keys := []string{}
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := []string{}
	for _, key := range keys {
		var entry strings.Builder
		entry.WriteString(key)
		for _, interval := range set[key] {
			fmt.Fprintf(&entry, ":%d", interval.first)
			if interval.last > interval.first {
				fmt.Fprintf(&entry, "-%d", interval.last)
			}
		}
		entries = append(entries, entry.String())
	}
	return strings.Join(entries, ",")
}
