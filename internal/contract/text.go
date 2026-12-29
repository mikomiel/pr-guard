package contract

import "strings"

// MaxInputs is the maximum number of inputs a preview can declare.
const MaxInputs = maxInputs

// IsTitle and IsBody apply the limits of a PublishRequest to a text that the
// backend did not get from the caller.
func IsTitle(title string) bool { return validLine(title, maxTitle) }

// IsBody reports whether body can be a description.
func IsBody(body string) bool { return validBody(body) }

// IsInputName reports whether name can identify a declared input.
func IsInputName(name string) bool { return isInputName(name) }

// IsInputValue reports whether value is a valid input text or list of texts.
func IsInputValue(value any) bool { return isInputValue(value) }

// IsLine reports whether s is a single non-blank line within the contract limit.
func IsLine(s string) bool { return isLine(s) }

// IsClientName reports whether name is 1 to 100 printable ASCII characters.
func IsClientName(name string) bool {
	return name != "" && len(name) <= 100 && !strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r > '~' })
}
