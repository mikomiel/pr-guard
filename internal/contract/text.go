package contract

// IsTitle and IsBody apply the limits of a PublishRequest to a text that the
// backend did not get from the caller.
func IsTitle(title string) bool { return validLine(title, maxTitle) }

// IsBody reports whether body can be a description.
func IsBody(body string) bool { return validBody(body) }
