package apidoc

import (
	"strings"
	"testing"
)

func TestNullLocationSurvivesArrayValues(t *testing.T) {
	err := checkNoNull([]byte(`{"items":["value",{"other":"text"},null]}`))
	if err == nil || !strings.Contains(err.Error(), `near "items"`) {
		t.Fatal(err)
	}
}
