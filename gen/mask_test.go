package gen

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGeneratedMask(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "enums.yaml")
	putConfig(t, config, "package: fixture\nmasks: [{name: Access, bits: {write: 63, read: 0}}]")
	if err := GenerateEnumsInDir(dir, false); err != nil {
		t.Fatal(err)
	}
	if err := GenerateEnumsInDir(dir, true); err != nil {
		t.Fatal(err)
	}
	test := filepath.Join(dir, "mask_test.go")
	putConfig(t, test, `package fixture
import "testing"
func TestAccess(t *testing.T) {
	var empty Access
	if !empty.Valid() || !empty.HasAll(0) || empty.HasAny(0) || empty.HasAny(ACCESS_READ) { t.Fatal("empty set") }
	both := ACCESS_READ | ACCESS_WRITE
	if ACCESS_READ != 1 || ACCESS_WRITE != 1<<63 || !both.Valid() { t.Fatal("bit positions") }
	if !both.HasAll(both) || ACCESS_READ.HasAll(both) || !ACCESS_READ.HasAny(both) { t.Fatal("membership") }
	if empty.With(both).Without(ACCESS_WRITE) != ACCESS_READ || empty != 0 { t.Fatal("update") }
	if Access(2).Valid() || (both | 2).Valid() { t.Fatal("unknown bit") }
}`)
	cmd := exec.Command("go", "test", filepath.Join(dir, "gen_access.go"), test, "-count=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	putConfig(t, config, "package: fixture\nmasks: [{name: Access, bits: {read: 0}}]")
	if err := GenerateEnumsInDir(dir, true); err == nil {
		t.Fatal("check accepted stale mask")
	}
}

func TestInvalidMasks(t *testing.T) {
	for _, bits := range []string{"{}", "{a: -1}", "{a: 64}", "{a: 1.5}", "{a: null, b: 0}", "{a: 0, b: 0}", "{a: 0, a: 1}", "{a: 0, A: 1}", "{bad-name: 2}"} {
		t.Run(bits, func(t *testing.T) {
			dir := t.TempDir()
			putConfig(t, filepath.Join(dir, "enums.yaml"), "package: fixture\nmasks: [{name: Access, bits: "+bits+"}]")
			if err := GenerateEnumsInDir(dir, false); err == nil {
				t.Fatal("accepted invalid bits")
			}
		})
	}
	dir := t.TempDir()
	putConfig(t, filepath.Join(dir, "enums.yaml"), statusConfig)
	putConfig(t, filepath.Join(dir, "other_enums.yaml"), "package: fixture\nmasks: [{name: StateMapping, bits: {read: 0}}]")
	if err := GenerateEnumsInDir(dir, false); err == nil {
		t.Fatal("accepted collision with enum helper")
	}
}
