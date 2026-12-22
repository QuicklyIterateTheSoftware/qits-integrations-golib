package docker

import (
	"errors"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// ErrRefused is what every belt's error matches with errors.Is: a value that
// may not reach an argv, refused before any process starts. Java threw an
// IllegalArgumentException; the message text is the Java one, word for word,
// because embedders' answers and logs carry it (the javalib's "belts keep
// their wording").
var ErrRefused = errors.New("refused")

// RefusedError is a belt's refusal. Its Error() is the Java message.
type RefusedError struct{ msg string }

func (e *RefusedError) Error() string        { return e.msg }
func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

func refusal(msg string) error { return &RefusedError{msg: msg} }

// refuse is ContainersIdentifiers.refuse / HostArgvBelts.refuse:
// "Invalid <what>: <safely(value)>".
func refuse(what, value string) error {
	return refusal("Invalid " + what + ": " + Safely(value))
}

// echoMaxChars is how much of a refused value a message echoes.
const echoMaxChars = 80

// Safely renders a refused value for a message: quoted, control characters
// replaced by '?', cut at 80 code points with "'..." when longer, so a value
// can never forge a second log line. Java: ContainersIdentifiers.safely.
// Go has no null string; Java's "(null)" has no counterpart here.
func Safely(value string) string {
	var out strings.Builder
	n := 0
	for _, r := range value {
		if n == echoMaxChars {
			break
		}
		if isISOControl(r) {
			r = '?'
		}
		out.WriteRune(r)
		n++
	}
	if javaLen(value) > echoMaxChars {
		return "'" + out.String() + "'..."
	}
	return "'" + out.String() + "'"
}

// javaLen is String.length(): UTF-16 code units, so a length belt counts what
// the Java one counted.
func javaLen(s string) int {
	if !utf8.ValidString(s) {
		return len(s)
	}
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// isISOControl is Character.isISOControl: U+0000..U+001F and U+007F..U+009F.
func isISOControl(r rune) bool {
	return r <= 0x1f || (r >= 0x7f && r <= 0x9f)
}

// isJavaWhitespace is Character.isWhitespace: the Unicode space, line and
// paragraph separators except the no-break ones, plus \t \n \v \f \r and
// U+001C..U+001F.
func isJavaWhitespace(r rune) bool {
	switch {
	case r == '\t' || r == '\n' || r == '\v' || r == '\f' || r == '\r':
		return true
	case r >= 0x1c && r <= 0x1f:
		return true
	case r == 0x00a0 || r == 0x2007 || r == 0x202f:
		return false
	case r == ' ' || r == 0x1680 || (r >= 0x2000 && r <= 0x200a) || r == 0x2028 || r == 0x2029 ||
		r == 0x205f || r == 0x3000:
		return true
	}
	return false
}

func anyRune(s string, pred func(rune) bool) bool {
	for _, r := range s {
		if pred(r) {
			return true
		}
	}
	return false
}

// isBlank is String.isBlank: empty or only whitespace.
func isBlank(s string) bool {
	for _, r := range s {
		if !isJavaWhitespace(r) {
			return false
		}
	}
	return true
}
