package domain

import "strings"

// AdContent is the submitted listing, without its owner or generated fields.
type AdContent struct {
	Title      string
	PriceCents int64
	PhotoURL   string
}

// Empty catches all-default imports without making a photo or a price mandatory.
func (a AdContent) Empty() bool {
	return a.PriceCents == 0 && strings.TrimSpace(a.Title) == "" && strings.TrimSpace(a.PhotoURL) == ""
}
