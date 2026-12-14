package kernel

import (
	"fmt"
	"net/mail"
	"strings"
	"unicode"
)

// strictEmail accepts one plain address and nothing else: no display
// name, no list, no comment, no whitespace or control character, exactly
// one '@' with something on each side. It returns the address lowercased,
// which is what every allowlist and duplicate check compares.
func strictEmail(s string) (string, error) {
	bad := fmt.Errorf("not one plain email address")
	if s == "" || strings.Count(s, "@") != 1 {
		return "", bad
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r > unicode.MaxASCII || strings.ContainsRune(`,;<>()"[]\:`, r) {
			return "", bad
		}
	}
	at := strings.IndexByte(s, '@')
	if at == 0 || at == len(s)-1 || !strings.Contains(s[at+1:], ".") {
		return "", bad
	}
	p, err := mail.ParseAddress(s)
	if err != nil || p.Name != "" || p.Address != s {
		return "", bad
	}
	return strings.ToLower(s), nil
}
