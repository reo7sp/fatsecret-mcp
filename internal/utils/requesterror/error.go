package requesterror

// Message is safe to show to the caller. Keep diagnostic context in wrapping errors.
type Message string

func (m Message) Error() string {
	return string(m)
}
