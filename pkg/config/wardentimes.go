package config

import "fmt"

// checkWardenTimes refuses penalty delays that are empty, not positive or
// falling, and a warden pair out of order; each pair rule names both keys.
func checkWardenTimes(c *Config) error {
	d := c.Auth.Penalty.Delays
	if len(d) == 0 {
		return fmt.Errorf("config: auth.penalty.delays is empty; it needs at least one delay (leave it out for the default)")
	}
	for i, v := range d {
		switch {
		case v <= 0:
			return fmt.Errorf("config: auth.penalty.delays[%d]: %d; every delay must be positive", i, v)
		case i > 0 && v < d[i-1]:
			return fmt.Errorf("config: auth.penalty.delays[%d]: %d is less than the delay before it, %d", i, v, d[i-1])
		}
	}
	w := c.WardenService
	switch {
	case w.SweepInterval >= w.SessionTTL:
		return fmt.Errorf("config: warden_service.sweep_interval %d must stay below warden_service.session_ttl %d, or a stale session holds its slot for up to two TTLs",
			w.SweepInterval, w.SessionTTL)
	case w.ClientDialTimeout >= w.SessionTTL:
		return fmt.Errorf("config: warden_service.client_dial_timeout %d must stay below warden_service.session_ttl %d, or a session expires while its renewal is still connecting",
			w.ClientDialTimeout, w.SessionTTL)
	}
	return nil
}
