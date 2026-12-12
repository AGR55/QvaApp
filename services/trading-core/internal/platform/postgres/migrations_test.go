package postgres_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// El runner de producción aplica todos los .sql en cada despliegue. Si una
// migración vieja vuelve a crear un índice que 0022 elimina, el índice revive
// en cada deploy y provoca locks de segundos. Este test estático lo impide.
func TestDroppedHunterIndexesAreNotRecreated(t *testing.T) {
	base := filepath.Join("..", "..", "..", "..", "db", "migrations")
	dropped := map[string]string{
		"idx_shadow_hunter_candidates_offer":    "0009_hunter.sql",
		"idx_shadow_hunter_candidates_decision": "0009_hunter.sql",
		"idx_shadow_hunter_events_offer":        "0010_hunter_events.sql",
		"idx_shadow_hunter_events_due":          "0010_hunter_events.sql",
		"idx_shadow_hunter_polls_polled":        "0017_runtime_config.sql",
	}
	files := map[string]string{}
	for name, file := range dropped {
		content, ok := files[file]
		if !ok {
			data, err := os.ReadFile(filepath.Join(base, file))
			if err != nil {
				t.Fatal(err)
			}
			content = string(data)
			files[file] = content
		}
		if strings.Contains(content, name+"\n") {
			t.Fatalf("%s vuelve a crear el índice eliminado %s", file, name)
		}
	}
}
