package config

import "fmt"

// validateWelcome refuses a welcome with nowhere to keep its entry, and a lock
// wait a waiter could not outlast a dead holder with.
func validateWelcome(cfg *Config) error {
	w := cfg.Welcome
	if w.LockWait <= w.LockTTL {
		return fmt.Errorf("config: welcome.welcome_lock_wait: %d must stay above welcome.welcome_lock_ttl %d", w.LockWait, w.LockTTL)
	}
	if w.MessageFile == "" {
		return nil
	}
	if _, ok := cfg.Dicts["metadata"]; !ok {
		return fmt.Errorf("config: welcome.welcome_message_file needs dicts.metadata to keep whom it welcomed, and there is none")
	}
	return nil
}
