package scheduler

// Refusal says why the scheduler did not carry out a valid request. Given the same state it
// refuses the same request again, so in a replicated log a Refusal is an ordinary result, unlike
// any other error.
type Refusal string

func (r Refusal) Error() string { return string(r) }

const (
	ErrQueueFull     = Refusal("queue full")
	ErrJobExists     = Refusal("already exists")
	ErrJobNotFound   = Refusal("job not found")
	ErrAlreadyQueued = Refusal("is already queued")
	ErrJobCancelled  = Refusal("was cancelled")
)
