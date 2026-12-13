package common

import "strings"

// SplitCSV splits a comma-separated list, trims spaces, and drops empty items.
// It returns nil when there are no items.
func SplitCSV(s string) []string {
	var result []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}
