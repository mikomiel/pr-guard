package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
)

func TestInputs(t *testing.T) {
	load := func(rest string) (*Config, error) {
		return Load(write(t, withForge+"[[repositories]]\nalias=\"a\"\nrepository=\"o/n\"\n"+rest))
	}
	t.Run("valid declarations", func(t *testing.T) {
		cfg, err := load(`
[[repositories.inputs]]
name = "risk"
description = "What can go wrong."
required = true
value = "low\nwith\ttab"

[[repositories.inputs]]
name = "areas"
description = "Affected areas."
many = true
value = ["core", "docs"]

[[repositories.inputs]]
name = "note"
description = "Optional note."

[[repositories.inputs]]
name = "labels"
description = "Optional list."
required = false
many = true

[[repositories]]
alias = "b"
repository = "o/m"
[[repositories.inputs]]
name = "risk"
description = "Same name in another repository."
`)
		if err != nil {
			t.Fatal(err)
		}
		wantA := []Input{
			{Name: "risk", Description: "What can go wrong.", Required: true, Value: "low\nwith\ttab"},
			{Name: "areas", Description: "Affected areas.", Many: true, Value: []string{"core", "docs"}},
			{Name: "note", Description: "Optional note."},
			{Name: "labels", Description: "Optional list.", Many: true},
		}
		wantB := []Input{{Name: "risk", Description: "Same name in another repository."}}
		if !reflect.DeepEqual(cfg.Repositories[0].Inputs, wantA) || !reflect.DeepEqual(cfg.Repositories[1].Inputs, wantB) {
			t.Fatalf("got a=%+v b=%+v", cfg.Repositories[0].Inputs, cfg.Repositories[1].Inputs)
		}
	})
	t.Run("max inputs allowed", func(t *testing.T) {
		var b strings.Builder
		for i := range contract.MaxInputs {
			fmt.Fprintf(&b, "[[repositories.inputs]]\nname=\"in-%d\"\ndescription=\"d\"\n", i+1)
		}
		cfg, err := load(b.String())
		if err != nil || len(cfg.Repositories[0].Inputs) != contract.MaxInputs {
			t.Fatalf("len=%d err=%v", len(cfg.Repositories[0].Inputs), err)
		}
	})
	t.Run("missing forge", func(t *testing.T) {
		const raw = "version=1\n[[repositories]]\nalias=\"a\"\n[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\n"
		if cfg, err := Load(write(t, raw)); cfg != nil || err == nil || err.Error() != "key inputs in entry 1 of repositories needs a [forge] table" {
			t.Fatalf("got %+v, %v", cfg, err)
		}
	})
	var thirtyThree strings.Builder
	for i := range contract.MaxInputs + 1 {
		fmt.Fprintf(&thirtyThree, "[[repositories.inputs]]\nname=\"in-%d\"\ndescription=\"d\"\n", i+1)
	}
	var thirtyThreeValues strings.Builder
	thirtyThreeValues.WriteString("[")
	for i := range 33 {
		if i > 0 {
			thirtyThreeValues.WriteByte(',')
		}
		fmt.Fprintf(&thirtyThreeValues, `"v%d"`, i)
	}
	thirtyThreeValues.WriteString("]")

	const (
		where1  = " in entry 1 of inputs in entry 1 of repositories"
		where2  = " in entry 2 of inputs in entry 1 of repositories"
		badList = "key inputs in entry 1 of repositories must be a list of 1 to 32 [[repositories.inputs]] tables"
		badName = "key name" + where1 + " must be a repository alias and not a publish argument"
		badDesc = "key description" + where1 + " must be one non-blank line of 1 to 500 characters"
		badOne  = "key value" + where1 + " must be a non-blank text of 1 to 4000 characters"
		badMany = "key value" + where1 + " must be a list of 1 to 32 non-blank texts of 1 to 4000 characters"
	)
	for _, tc := range []struct {
		name, rest, want string
	}{
		{"inputs not list", `inputs = "marker"`, badList},
		{"inputs empty", `inputs = []`, badList},
		{"inputs element not table", `inputs = ["marker"]`, badList},
		{"over max inputs", thirtyThree.String(), badList},
		{"unknown plain key", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nextra=\"marker\"", "unknown key extra" + where1},
		{"unknown hidden key", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nName=\"marker\"", "unknown key" + where1 + ", not shown because of its form"},
		{"missing name", "[[repositories.inputs]]\ndescription=\"marker\"", "key name is missing" + where1},
		{"non-string name", "[[repositories.inputs]]\nname=7\ndescription=\"d\"", badName},
		{"invalid alias name", "[[repositories.inputs]]\nname=\"Marker\"\ndescription=\"d\"", badName},
		{"collides with handle", "[[repositories.inputs]]\nname=\"handle\"\ndescription=\"d\"", badName},
		{"collides with paths", "[[repositories.inputs]]\nname=\"paths\"\ndescription=\"d\"", badName},
		{"collides with inputs", "[[repositories.inputs]]\nname=\"inputs\"\ndescription=\"d\"", badName},
		{"duplicate name", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\n[[repositories.inputs]]\nname=\"risk\"\ndescription=\"marker\"", "key name" + where2 + " repeats an earlier name"},
		{"missing description", "[[repositories.inputs]]\nname=\"risk\"", "key description is missing" + where1},
		{"non-string description", "[[repositories.inputs]]\nname=\"risk\"\ndescription=7", badDesc},
		{"blank description", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"   \"", badDesc},
		{"tab in description", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"a\\tmarker\"", badDesc},
		{"newline in description", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"a\\nmarker\"", badDesc},
		{"overlong description", fmt.Sprintf("[[repositories.inputs]]\nname=\"risk\"\ndescription=%q", "marker"+strings.Repeat("x", 495)), badDesc},
		{"non-bool required", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nrequired=\"marker\"", "key required" + where1 + " must be true or false"},
		{"non-bool many", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nmany=\"marker\"", "key many" + where1 + " must be true or false"},
		{"list value with single", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nvalue=[\"marker\"]", badOne},
		{"blank single value", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nvalue=\"  \"", badOne},
		{"overlong single value", fmt.Sprintf("[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nvalue=%q", "marker"+strings.Repeat("x", 3995)), badOne},
		{"non-string single value", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nvalue=7", badOne},
		{"single value with many", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nmany=true\nvalue=\"marker\"", badMany},
		{"empty list with many", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nmany=true\nvalue=[]", badMany},
		{"mixed list with many", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nmany=true\nvalue=[\"marker\", 7]", badMany},
		{"blank item with many", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nmany=true\nvalue=[\"marker\", \" \"]", badMany},
		{"too many items", "[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\nmany=true\nvalue=" + thirtyThreeValues.String(), badMany},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(tc.rest)
			if cfg != nil || err == nil || err.Error() != tc.want {
				t.Fatalf("got cfg=%+v err=%v, want %q", cfg, err, tc.want)
			}
			if strings.Contains(strings.ToLower(err.Error()), "marker") {
				t.Fatalf("error leaked value: %q", err.Error())
			}
		})
	}
}
