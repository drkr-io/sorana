// Package langtag handles the BCP 47 tags providers take.
package langtag

import "strings"

// Primary returns a BCP 47 tag's primary language subtag in lower
// case, the ISO 639 code providers take: "sk-SK" gives "sk".
func Primary(tag string) string {
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return strings.ToLower(tag)
}
