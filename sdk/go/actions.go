package sdk

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
)

const ActionsID = "local"

// GoModule identifies the SDK dependency in action modules.
const GoModule = "github.com/romanvolkov/flows/sdk/go"

type ActionCredential struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Required bool   `json:"required"`
}

// ActionContract describes a workflow module without starting its executable.
type ActionContract struct {
	Operations   []Operation        `json:"operations"`
	RequiredCLIs []string           `json:"required_clis,omitempty"`
	Credentials  []ActionCredential `json:"credentials,omitempty"`
}

var actionID = regexp.MustCompile(`^local\.[a-z][a-z0-9-]*$`)

func ParseActionContract(data []byte) (ActionContract, error) {
	var contract ActionContract
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&contract); err != nil {
		return contract, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return contract, fmt.Errorf("expected a single JSON action contract")
	}
	if len(contract.Operations) == 0 {
		return contract, fmt.Errorf("action contract must declare at least one operation")
	}
	seen := make(map[string]bool)
	for _, operation := range contract.Operations {
		if !actionID.MatchString(operation.ID) || seen[operation.ID] {
			return contract, fmt.Errorf("invalid or duplicate private operation %q", operation.ID)
		}
		seen[operation.ID] = true
	}
	for _, name := range contract.RequiredCLIs {
		if name == "" {
			return contract, fmt.Errorf("required CLI name is empty")
		}
	}
	for _, credential := range contract.Credentials {
		if credential.ID == "" || credential.Provider == "" {
			return contract, fmt.Errorf("action credentials require an ID and provider")
		}
	}
	return contract, nil
}

// ServeActions serves the handlers declared in the embedded action contract.
func ServeActions(data []byte, handlers map[string]Handler) error {
	contract, err := ParseActionContract(data)
	if err != nil {
		return err
	}
	for _, operation := range contract.Operations {
		if handlers[operation.ID] == nil {
			return fmt.Errorf("missing handler for %q", operation.ID)
		}
	}
	if len(handlers) != len(contract.Operations) {
		return fmt.Errorf("handlers contain an undeclared private operation")
	}
	return Serve(Manifest{ID: ActionsID, Operations: contract.Operations}, handlers)
}
