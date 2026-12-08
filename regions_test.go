package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegionCatalogRequiresExactlyFourNumericBounds(t *testing.T) {
	for _, bounds := range []string{"[-1,-1,1]", "[-1,-1,1,1,2]", "[-1,-1,null,1]"} {
		path := filepath.Join(t.TempDir(), "regions.json")
		contents := `{"default_layers":["poi"],"regions":[{"name":"test","bounds":` + bounds + `,"zoom":14,"revision":"v1","layers":["poi"]}]}`
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadRegionCatalog(path, []string{"test"}); err == nil {
			t.Errorf("accepted malformed bounds %s", bounds)
		}
	}
}
