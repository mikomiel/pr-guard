package config

import (
	"errors"
	"fmt"
	"slices"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// Input is one entry of [[repositories.inputs]].
type Input struct {
	Name        string
	Description string
	Required    bool
	Many        bool
	// Value is an optional suggestion: a string when Many is false, or a
	// []string when Many is true.
	Value any
}

func parseInputs(entry map[string]any, where string, r *Repository) error {
	value, found := entry["inputs"]
	if !found {
		return nil
	}
	notList := fmt.Errorf("key inputs%s must be a list of 1 to %d [[repositories.inputs]] tables", where, contract.MaxInputs)
	list, ok := value.([]any)
	if !ok || len(list) == 0 || len(list) > contract.MaxInputs {
		return notList
	}
	seen := make(map[string]bool, len(list))
	inputs := make([]Input, 0, len(list))
	for i, item := range list {
		table, ok := item.(map[string]any)
		if !ok {
			return notList
		}
		whereInput := fmt.Sprintf(" in entry %d of inputs%s", i+1, where)
		if err := knownKeys(table, whereInput, "name", "description", "required", "many", "value"); err != nil {
			return err
		}
		name, ok := table["name"].(string)
		switch {
		case table["name"] == nil:
			return errors.New("key name is missing" + whereInput)
		case !ok || !contract.IsInputName(name):
			return errors.New("key name" + whereInput + " must be a repository alias and not a publish argument")
		case seen[name]:
			return errors.New("key name" + whereInput + " repeats an earlier name")
		}
		seen[name] = true
		description, ok := table["description"].(string)
		switch {
		case table["description"] == nil:
			return errors.New("key description is missing" + whereInput)
		case !ok || !contract.IsLine(description):
			return errors.New("key description" + whereInput + " must be one non-blank line of 1 to 500 characters")
		}
		in := Input{Name: name, Description: description}
		if raw, found := table["required"]; found {
			if in.Required, ok = raw.(bool); !ok {
				return errors.New("key required" + whereInput + " must be true or false")
			}
		}
		if raw, found := table["many"]; found {
			if in.Many, ok = raw.(bool); !ok {
				return errors.New("key many" + whereInput + " must be true or false")
			}
		}
		if raw, found := table["value"]; found {
			if in.Many {
				items, ok := texts(raw)
				if !ok || !contract.IsInputValue(items) {
					return errors.New("key value" + whereInput + " must be a list of 1 to 32 non-blank texts of 1 to 4000 characters")
				}
				in.Value = slices.Clone(items)
			} else {
				text, ok := raw.(string)
				if !ok || !contract.IsInputValue(text) {
					return errors.New("key value" + whereInput + " must be a non-blank text of 1 to 4000 characters")
				}
				in.Value = text
			}
		}
		inputs = append(inputs, in)
	}
	r.Inputs = inputs
	return nil
}
