// Package statuslog outputs status messages to stderr.
package statuslog

import (
	"fmt"
	"os"
)

// Send writes a message to stderr.
func Send(msg string) error {
	fmt.Fprintln(os.Stderr, msg)
	return nil
}

// Sendf is a printf-style convenience wrapper.
func Sendf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
