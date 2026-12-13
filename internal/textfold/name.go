// Package textfold provides database-independent filename matching.
package textfold

import (
	"strings"

	"golang.org/x/text/unicode/norm"
)

// FoldName NFC-normalizes, lowercases, and unifies dotted and dotless I.
func FoldName(s string) string {
	s = strings.ToLower(norm.NFC.String(s))
	s = strings.ReplaceAll(s, "\u0307", "")
	return strings.ReplaceAll(s, "ı", "i")
}
