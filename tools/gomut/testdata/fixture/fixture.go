// Package fixture is gomut's test subject: Max has mutants its seeded test kills and one it
// cannot, an equivalent one; Min's only a unit test kills; Sum has one that does not build.
package fixture

// Max is the larger of a and b.
func Max(a, b int) int {
	if a < b {
		return b
	}
	return a
}

// Sum is the sum of xs; its one mutant, without the call to add, does not compile.
func Sum(xs []int) int {
	s := 0
	add := func(x int) { s += x }
	for _, x := range xs {
		add(x)
	}
	return s
}

// Min is the smaller of a and b.
func Min(a, b int) int {
	if a > b {
		return b
	}
	return a
}
