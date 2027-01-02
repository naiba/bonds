package models

import (
	"hash/fnv"
	"net/url"
	"strings"

	"gorm.io/gorm"
)

// DavFilenameKey narrows ownership lookups, never establishes identity.
// Relative mappings already contain a decoded filename. Absolute hrefs
// still carry URI escapes. Directory, query and hash collisions are resolved
// by comparing the full resource keys in the subscription's origin.
func DavFilenameKey(href string) int64 {
	name := href[strings.LastIndexByte(href, '/')+1:]
	if !strings.HasPrefix(href, "/") || strings.HasPrefix(href, "//") {
		if u, err := url.Parse(href); err == nil {
			path := u.EscapedPath()
			name, _ = url.PathUnescape(path[strings.LastIndexByte(path, '/')+1:])
		}
	}
	h := fnv.New64a()
	h.Write([]byte(name))
	// Zero denotes an unindexed legacy row.
	key := int64(h.Sum64())
	if key == 0 {
		return 1
	}
	return key
}

func (s *ContactSubscriptionState) BeforeSave(*gorm.DB) error {
	s.DavFilenameKey = DavFilenameKey(s.DistantURI)
	return nil
}
