package locks

// DefaultPrefixes are a Redis backend's prefixes with no option given.
func DefaultPrefixes() (key, channel string) {
	b := NewRedisBackend(nil)
	return b.keyPrefix, b.chPrefix
}

// GoIDReads is how many times the package read a goroutine's ID.
func GoIDReads() int64 { return goIDReads.Load() }

// LostOpen is how many holds are lost and not yet released.
func LostOpen() int64 { return openHolds.lostOpen.Load() }
