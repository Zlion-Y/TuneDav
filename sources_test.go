package main

import (
	"errors"
	"reflect"
	"testing"
)

func TestSourcePriorityKeepsManualOrderAcrossModes(t *testing.T) {
	a, err := openApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.Close() })
	for i, health := range []float64{60, 60, 90, 99} {
		if _, err := a.db.Exec(`INSERT INTO sources(name,script,url,enabled,sort_order,platforms,health)
			VALUES('fixture','','',?,?,'wy',?)`, i != 3, i+1, health); err != nil {
			t.Fatal(err)
		}
	}
	check := func(sources []*Source, want []int64) {
		t.Helper()
		var ids []int64
		for _, source := range sources {
			ids = append(ids, source.ID)
		}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("source order %v, want %v", ids, want)
		}
	}
	if err := a.moveSource(t.Context(), 1, 0, 3); err != nil {
		t.Fatal(err)
	}
	if err := a.moveSource(t.Context(), 3, 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := a.moveSource(t.Context(), 2, 0, 5); !errors.Is(err, errSourcePosition) {
		t.Fatalf("out-of-range move: %v", err)
	}
	check(a.listSources(), []int64{2, 1, 3, 4})
	a.setSetting("sort_mode", "auto")
	check(a.orderedSources("wy"), []int64{3, 2, 1})
	a.setSetting("sort_mode", "manual")
	check(a.orderedSources("wy"), []int64{2, 1, 3})
}
