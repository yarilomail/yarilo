package ftsservice

import "time"

// testOpts fills what a test leaves unset with the chart's values: the package
// substitutes nothing, the config and these tests do.
func testOpts(o Options) Options {
	if o.Workers == 0 {
		o.Workers = 1
	}
	if o.CommitLimit == 0 {
		o.CommitLimit = 500
	}
	// The defaults of fts_index_busy_retries, _retry_delay_ms and _retry_max_delay.
	if o.BusyRetries == 0 {
		o.BusyRetries, o.BusyRetryDelay, o.BusyRetryMaxDelay = 6, 500*time.Millisecond, 30*time.Second
	}
	return o
}
