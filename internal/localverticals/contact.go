package localverticals

import (
	"regexp"
	"strings"
)

var contactCharacters = regexp.MustCompile(`^\+?[0-9 ().-]{8,32}$`)
var contactDigits = regexp.MustCompile(`^\+?[1-9][0-9]{7,14}$`)

func validMarketplaceContact(value string, whatsApp bool) bool {
	value = strings.TrimSpace(value)
	if !contactCharacters.MatchString(value) {
		return false
	}
	normalized := strings.NewReplacer(" ", "", "(", "", ")", "", ".", "", "-", "").Replace(value)
	return contactDigits.MatchString(normalized) && (!whatsApp || strings.HasPrefix(normalized, "+"))
}
