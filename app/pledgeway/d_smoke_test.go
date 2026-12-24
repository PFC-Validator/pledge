package pledgeway_test

import "testing"

// The whole set of market modules starts, runs a block and survives a restart.
func TestDSmoke(t *testing.T) {
	c := New(t)
	c.NextBlock(2)
	c.Restart()
	c.NextBlock(2)
}
