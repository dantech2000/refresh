package domain_test

import (
	"go/build"
	"testing"
)

func TestDomainUsesStandardLibrary(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range pkg.Imports {
		dep, err := build.Import(path, ".", build.FindOnly)
		if err != nil || !dep.Goroot {
			t.Errorf("domain dependency %q is outside the standard library", path)
		}
	}
}
