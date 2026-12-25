// Package salt holds the number that gives every simulated run another schedule. It is apart from sim so that
// the tests of the packages sim imports can set it too.
package salt

var salt uint64

// Set gives every run made from here on another schedule from the same seed, as a change to what the product
// sends or writes would; 0, the default, leaves each seed the run it has. -seeds.salt sets it, before any test runs.
func Set(n uint64) { salt = n }

// Seed is seed under the salt: seed itself at 0, and at any other salt one of its own for each seed.
func Seed(seed uint64) uint64 {
	if salt == 0 {
		return seed
	}
	// splitmix64's finalizer.
	z := salt * 0x9e3779b97f4a7c15
	z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
	z = (z ^ z>>27) * 0x94d049bb133111eb
	return seed ^ z ^ z>>31
}
