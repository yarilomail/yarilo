package config

import (
	"fmt"
	"strings"
)

// validateWelcome refuses a welcome with nowhere to keep whom it welcomed, and
// a path whose %d would not name one file.
func validateWelcome(cfg *Config) error {
	f := cfg.Welcome.MessageFile
	if f == "" {
		return nil
	}
	if strings.Count(f, "%d") > 1 {
		return fmt.Errorf("config: welcome.welcome_message_file %q: %%d may appear once", f)
	}
	if _, ok := cfg.Dicts["metadata"]; !ok {
		return fmt.Errorf("config: welcome.welcome_message_file needs dicts.metadata to keep whom it welcomed, and there is none")
	}
	return nil
}
