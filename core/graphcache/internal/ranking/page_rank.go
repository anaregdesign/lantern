package ranking

import "errors"

// DefaultPPRResultLimit bounds non-seed results when a Core caller passes zero.
const DefaultPPRResultLimit = 1024

// ErrInvalidPPRResultLimit means a caller supplied a negative topN.
var ErrInvalidPPRResultLimit = errors.New("graphcache: PPR result limit must be non-negative")

// PPRResultLimit validates or defaults the number of non-seed results.
func PPRResultLimit(topN int) (int, error) {
	if topN < 0 {
		return 0, ErrInvalidPPRResultLimit
	}
	if topN == 0 {
		return DefaultPPRResultLimit, nil
	}
	return topN, nil
}
