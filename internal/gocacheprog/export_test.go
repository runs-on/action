package gocacheprog

// SetBeforeChtimes runs f between a path's check and its new times, until the
// returned function restores the default.
func SetBeforeChtimes(f func(path string)) (restore func()) {
	beforeChtimes = f
	return func() { beforeChtimes = nil }
}
