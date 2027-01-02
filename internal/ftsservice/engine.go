package ftsservice

import (
	"fmt"

	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// BuildEngine resolves the configured fts_engine; a missing or unknown
// name fails startup.
func BuildEngine(cfg config.FTSConfig, onNFS func(dir string) bool) (fts.Engine, error) {
	switch cfg.Engine {
	case "flatcurve":
		return newFlatcurveEngine(cfg, onNFS)
	case "bleve":
		return nil, fmt.Errorf("ftsservice: engine %q arrives with its own stream", cfg.Engine)
	case "":
		return nil, fmt.Errorf("ftsservice: fts_engine is required when fts is enabled")
	default:
		return nil, fmt.Errorf("ftsservice: unknown fts_engine %q", cfg.Engine)
	}
}
