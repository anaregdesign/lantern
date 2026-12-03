// Package rowcodec owns the physical GraphStore row format.
package rowcodec

import "errors"

var ErrInvalidRow = errors.New("graphstore: invalid graph row")
