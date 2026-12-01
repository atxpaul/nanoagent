package tools

// Failure is an expected tool error whose text is safe to show to the model and
// the user: it never contains host paths or internal details.
type Failure string

func (f Failure) Error() string { return string(f) }
