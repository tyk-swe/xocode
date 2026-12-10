package check

import "testing"

func NoError(t testing.TB, err error, operation ...string) {
	t.Helper()
	if err == nil {
		return
	}
	if len(operation) != 0 {
		t.Fatalf("%s: %v", operation[0], err)
	}
	t.Fatal(err)
}
