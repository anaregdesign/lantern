package query

// FailureKind identifies a search decision independently of its transport.
type FailureKind uint8

const (
	InvalidRequest FailureKind = iota + 1
	Disabled
	PositionsDisabled
	IndexIncomplete
	WorkBudgetExhausted
	AdmissionSaturated
	InvalidCursor
	StaleCursor
	ContextFailure
	InternalFailure
)

type Failure struct {
	Kind     FailureKind
	WorkKind string
	Cause    error
}

func (e *Failure) Error() string { return e.Cause.Error() }
func (e *Failure) Unwrap() error { return e.Cause }

// OutputRefusal preserves the outcome and original error of the caller's
// response materialization reservation.
type OutputRefusal struct {
	Outcome OutputOutcome
	Cause   error
	// Status is the refusal returned after higher-priority read failures
	// have been checked against Cause.
	Status error
}

func (e *OutputRefusal) Error() string { return e.Cause.Error() }
func (e *OutputRefusal) Unwrap() error { return e.Cause }

type OutputOutcome uint8

const (
	OutputExhausted OutputOutcome = iota + 1
	OutputUnavailable
	OutputInterrupted
)

func searchFailure(kind FailureKind, cause error) error {
	return &Failure{Kind: kind, Cause: cause}
}
