package postgres_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/stokaro/ptah-console/internal/postgres"
)

func TestConfigurationRevisionDependsOnTheKeyAndEveryPart(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	first, same := testSeal(t, "a1"), testSeal(t, "a1")
	other := testSeal(t, "b2")
	config := []byte("{\"id\":\"console\"}")
	one, two := []byte("first part"), []byte("second part")
	current := first.Revision(config, one, two)

	c.Assert(same.Revision(config, one, two), qt.Equals, current)
	c.Assert(other.Revision(config, one, two), qt.Not(qt.Equals), current)
	c.Assert(first.Revision(config, two, one), qt.Not(qt.Equals), current)
	c.Assert(first.Revision(config, []byte("first partsecond part")), qt.Not(qt.Equals), current)
}

func testSeal(t *testing.T, pair string) *postgres.Seal {
	t.Helper()
	c := qt.New(t)
	path := filepath.Join(t.TempDir(), "seal-key")
	c.Assert(os.WriteFile(path, []byte(strings.Repeat(pair, 32)), 0o600), qt.IsNil)
	seal, err := postgres.LoadSeal(path)
	c.Assert(err, qt.IsNil)
	return seal
}
