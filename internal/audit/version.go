package audit

import (
	"strconv"
	"strings"
)

// CompareVersions compares two dotted-numeric version strings the way a person
// reads them: "1.10" is after "1.2", which a string comparison gets wrong.
// It returns a negative number if a < b, 0 if they are equal and a positive
// number if a > b. A part that is not a number is compared as text, and a missing
// part is smaller than a present one ("1.2" is before "1.2.1").
func CompareVersions(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var sa, sb string
		if i < len(pa) {
			sa = pa[i]
		}
		if i < len(pb) {
			sb = pb[i]
		}
		ia, errA := strconv.Atoi(sa)
		ib, errB := strconv.Atoi(sb)
		if errA == nil && errB == nil {
			if ia != ib {
				return ia - ib
			}
		} else if sa != sb {
			if sa < sb {
				return -1
			}
			return 1
		}
	}
	return 0
}
