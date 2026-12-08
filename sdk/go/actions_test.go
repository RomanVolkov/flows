package sdk

import "testing"

func TestActionContract(t *testing.T) {
	valid := []byte(`{"operations":[{"id":"local.run","description":"Run"}]}`)
	if _, err := ParseActionContract(valid); err != nil {
		t.Fatal(err)
	}
	if err := ServeActions(valid, nil); err == nil {
		t.Fatal("missing handler accepted")
	}
	for _, data := range []string{
		`{"operations":[{"id":"shared.run"}]}`,
		`{"operations":[{"id":"local.run"},{"id":"local.run"}]}`,
		`{"operations":[{"id":"local.run"}]} {}`,
	} {
		if _, err := ParseActionContract([]byte(data)); err == nil {
			t.Fatalf("invalid contract accepted: %s", data)
		}
	}
}
