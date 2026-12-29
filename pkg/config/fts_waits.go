package config

import "fmt"

// checkFTSWaits keeps the search's poll below its stall time and the stall
// below the whole wait, and a busy pass's first delay within its max (#3064).
func checkFTSWaits(cfg *Config) error {
	f := &cfg.FTS
	switch {
	case f.SearchPollIntervalMs >= f.SearchStallTimeoutMs:
		return fmt.Errorf("config: fts.fts_search_poll_interval_ms %d must stay below fts.fts_search_stall_timeout_ms %d, or one flat poll is a stall",
			f.SearchPollIntervalMs, f.SearchStallTimeoutMs)
	case f.SearchStallTimeoutMs >= f.SearchTimeoutSecs*1000:
		return fmt.Errorf("config: fts.fts_search_stall_timeout_ms %d must stay below fts.fts_search_timeout %d s, or a stalled pass is never told from a slow one",
			f.SearchStallTimeoutMs, f.SearchTimeoutSecs)
	case f.IndexBusyRetryDelayMs > f.IndexBusyRetryMaxDelay*1000:
		return fmt.Errorf("config: fts.fts_index_busy_retry_delay_ms %d must not be above fts.fts_index_busy_retry_max_delay %d s",
			f.IndexBusyRetryDelayMs, f.IndexBusyRetryMaxDelay)
	}
	return nil
}
