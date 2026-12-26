package main

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

type davNameIndex struct {
	byID   map[int64]string
	byStem map[string]int64
}

func davTitleStem(t *Track) string {
	name := sanitizeFilename(t.Name)
	// Some clients decode URL path components twice, including form-style plus signs.
	name = strings.NewReplacer("+", "＋", "%", "％").Replace(name)
	if name == "" {
		return "曲目"
	}
	return name
}

func buildDAVNameIndex(tracks []*Track) davNameIndex {
	index := davNameIndex{byID: make(map[int64]string, len(tracks)), byStem: make(map[string]int64, len(tracks))}
	ordered := make([]*Track, 0, len(tracks))
	for _, t := range tracks {
		if t.Mode == "local" || validTrackID(t.Platform, t.PlatformID) {
			ordered = append(ordered, t)
		}
	}
	// Use the database ID to keep duplicate names stable when a playlist changes order.
	slices.SortFunc(ordered, func(a, b *Track) int { return cmp.Compare(a.ID, b.ID) })
	reserved := map[string]bool{"cover": true}
	for _, t := range ordered {
		reserved[strings.ToLower(davTitleStem(t))] = true
	}
	used := map[string]bool{"cover": true}
	next := make(map[string]int)
	for _, t := range ordered {
		stem := davTitleStem(t)
		key := strings.ToLower(stem)
		if used[key] {
			n := max(2, next[key])
			for {
				variant := stem + " (" + strconv.Itoa(n) + ")"
				n++
				if k := strings.ToLower(variant); !reserved[k] && !used[k] {
					next[key] = n
					stem = variant
					break
				}
			}
		}
		key = strings.ToLower(stem)
		used[key] = true
		index.byID[t.ID], index.byStem[key] = stem, t.ID
	}
	return index
}

func (a *App) davNamesFor(folder string, load func() []*Track) davNameIndex {
	a.davNameMu.Lock()
	defer a.davNameMu.Unlock()
	if names, ok := a.davNames[folder]; ok {
		return names
	}
	if len(a.davNames) >= 64 {
		clear(a.davNames)
	}
	names := buildDAVNameIndex(load())
	a.davNames[folder] = names
	return names
}

func (a *App) invalidateDAVNames() {
	a.davNameMu.Lock()
	clear(a.davNames)
	a.davNameMu.Unlock()
}
