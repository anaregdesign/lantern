package graph

// DegreeDirection selects which incident edges count toward a Vertex's degree.
type DegreeDirection uint8

const (
	DegreeOut DegreeDirection = iota
	DegreeIn
	// DegreeBoth counts incoming and outgoing edges, including a self-loop twice.
	DegreeBoth
)

// DegreeEntry describes one ranked Vertex and the sum of its live Edge weights.
type DegreeEntry[S comparable] struct {
	Key            S
	Degree         uint64
	WeightedDegree float64
}
