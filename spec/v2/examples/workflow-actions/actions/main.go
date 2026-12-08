package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"log"
	"strings"

	sdk "github.com/romanvolkov/flows/sdk/go"
)

//go:embed actions.json
var contract []byte

func main() {
	if err := sdk.ServeActions(contract, map[string]sdk.Handler{"local.format": format}); err != nil {
		log.Fatal(err)
	}
}

func format(_ context.Context, invocation sdk.InvokeContext) (any, error) {
	var input struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(invocation.Input, &input); err != nil {
		return nil, err
	}
	return map[string]string{"summary": strings.ToUpper(strings.TrimSpace(input.Text))}, nil
}
