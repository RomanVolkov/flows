package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"

	sdk "github.com/romanvolkov/flows/sdk/go"
)

// CheckActions compares the executable's operation metadata with its static contract.
func CheckActions(ctx context.Context, receipt BuildReceipt, contract sdk.ActionContract) error {
	data, err := os.ReadFile(receipt.BinaryPath)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != receipt.BinaryDigest {
		return fmt.Errorf("action executable failed binary integrity verification")
	}
	manifest, err := Describe(ctx, receipt.BinaryPath)
	if err != nil {
		return err
	}
	if manifest.ID != sdk.ActionsID || len(manifest.Operations) != len(contract.Operations) {
		return fmt.Errorf("action executable does not match actions.json")
	}
	expected := make(map[string]sdk.Operation)
	for _, operation := range contract.Operations {
		expected[operation.ID] = operation
	}
	for _, op := range manifest.Operations {
		want, ok := expected[op.ID]
		if !ok || op.Description != want.Description || op.ReadOnly != want.ReadOnly ||
			!slices.Equal(op.Milestones, want.Milestones) ||
			!sameSchema(op.InputSchema, want.InputSchema) || !sameSchema(op.OutputSchema, want.OutputSchema) {
			return fmt.Errorf("action executable operation %q does not match actions.json", op.ID)
		}
		delete(expected, op.ID)
	}
	return nil
}

func sameSchema(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	var x, y any
	first := json.NewDecoder(strings.NewReader(string(a)))
	second := json.NewDecoder(strings.NewReader(string(b)))
	first.UseNumber()
	second.UseNumber()
	return first.Decode(&x) == nil && second.Decode(&y) == nil && reflect.DeepEqual(x, y)
}
