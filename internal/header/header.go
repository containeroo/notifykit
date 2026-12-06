// Package header provides shared case-insensitive header configuration.
package header

import (
	"fmt"
	"maps"
	"net/textproto"
	"slices"
)

// Merge copies header maps in order, with later maps overriding earlier ones.
// Within one map canonical spelling wins; otherwise the lexically last spelling wins.
func Merge(sources ...map[string]string) map[string]string {
	var result map[string]string
	for _, source := range sources {
		if len(source) == 0 {
			continue
		}
		if result == nil {
			result = make(map[string]string, len(source))
		}
		for _, name := range slices.Sorted(maps.Keys(source)) {
			canonical := textproto.CanonicalMIMEHeaderKey(name)
			if name != canonical {
				if _, exists := source[canonical]; exists {
					continue
				}
			}
			result[canonical] = source[name]
		}
	}
	return result
}

// ValidateUnique rejects case-insensitive duplicates in directly constructed header maps.
func ValidateUnique(headers map[string]string) error {
	seen := make(map[string]struct{}, len(headers))
	for name := range headers {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if _, exists := seen[canonical]; exists {
			return fmt.Errorf("duplicate header %q", canonical)
		}
		seen[canonical] = struct{}{}
	}
	return nil
}
