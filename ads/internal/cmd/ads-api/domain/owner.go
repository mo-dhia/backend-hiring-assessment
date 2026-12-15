package domain

import (
	"regexp"
	"strings"
)

// PostgreSQL accepts optional hyphens between groups of four hex digits
// and optional braces around the entire UUID.
var uuidGroups = regexp.MustCompile(`^[[:xdigit:]]{4}(-?[[:xdigit:]]{4}){7}$`)

// ValidOwnerUUID accepts the owner spellings supported by the ads database.
func ValidOwnerUUID(id UserID) bool {
	raw := id.String()
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		raw = raw[1 : len(raw)-1]
	}
	return uuidGroups.MatchString(raw)
}

// OwnerKey groups already validated UUIDs across all supported spellings.
func OwnerKey(id UserID) string {
	return strings.ToLower(strings.ReplaceAll(strings.Trim(id.String(), "{}"), "-", ""))
}
