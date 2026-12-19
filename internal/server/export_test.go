package server

// SetFreeBytesForTest replaces the free disk space probe and returns a restore func.
func SetFreeBytesForTest(f func(string) (int64, error)) func() {
	old := freeBytes
	freeBytes = f
	return func() { freeBytes = old }
}
