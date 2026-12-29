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
	cfg, err := load("[[repositories.inputs]]\nname=\"risk\"\ndescription=\"What can go wrong.\"\nrequired=true\nvalue=\"low\\nwith\\ttab\"\n" +
		"[[repositories.inputs]]\nname=\"areas\"\ndescription=\"Affected areas.\"\nmany=true\nvalue=[\"core\",\"docs\"]\n" +
		"[[repositories.inputs]]\nname=\"note\"\ndescription=\"Optional note.\"\n" +
		"[[repositories.inputs]]\nname=\"labels\"\ndescription=\"Optional list.\"\nrequired=false\nmany=true\n" +
		"[[repositories]]\nalias=\"b\"\nrepository=\"o/m\"\n[[repositories.inputs]]\nname=\"risk\"\ndescription=\"Same name in another repository.\"\n")
	wantA := []Input{
		{Name: "risk", Description: "What can go wrong.", Required: true, Value: "low\nwith\ttab"},
		{Name: "areas", Description: "Affected areas.", Many: true, Value: []string{"core", "docs"}},
		{Name: "note", Description: "Optional note."},
		{Name: "labels", Description: "Optional list.", Many: true},
	}
	if err != nil || !reflect.DeepEqual(cfg.Repositories[0].Inputs, wantA) ||
		!reflect.DeepEqual(cfg.Repositories[1].Inputs, []Input{{Name: "risk", Description: "Same name in another repository."}}) {
		t.Fatalf("valid: cfg=%+v err=%v", cfg, err)
	}
	makeInputs := func(n int) string {
		items := make([]string, n)
		for i := range n {
			items[i] = fmt.Sprintf(`{name="in-%d",description="d"}`, i+1)
		}
		return "inputs=[" + strings.Join(items, ",") + "]"
	}
	if cfg, err := load(makeInputs(contract.MaxInputs)); err != nil || len(cfg.Repositories[0].Inputs) != contract.MaxInputs {
		t.Fatalf("max inputs: %v", err)
	}
	if cfg, err := Load(write(t, "version=1\n[[repositories]]\nalias=\"a\"\n[[repositories.inputs]]\nname=\"risk\"\ndescription=\"d\"\n")); cfg != nil || err == nil ||
		err.Error() != "key inputs in entry 1 of repositories needs a [forge] table" {
		t.Fatalf("missing forge: %+v, %v", cfg, err)
	}
	vals := make([]string, 33)
	for i := range vals {
		vals[i] = fmt.Sprintf(`"v%d"`, i)
	}
	const (
		where1  = " in entry 1 of inputs in entry 1 of repositories"
		where2  = " in entry 2 of inputs in entry 1 of repositories"
		badList = "key inputs in entry 1 of repositories must be a list of 1 to 32 [[repositories.inputs]] tables"
		badName = "key name" + where1 + " must be a repository alias and not a publish argument"
		badDesc = "key description" + where1 + " must be one non-blank line of 1 to 500 characters"
		badOne  = "key value" + where1 + " must be a non-blank text of 1 to 4000 characters"
		badMany = "key value" + where1 + " must be a list of 1 to 32 non-blank texts of 1 to 4000 characters"
	)
	for _, tc := range []struct{ name, rest, want string }{
		{"inputs not list", `inputs="marker"`, badList},
		{"inputs empty", `inputs=[]`, badList},
		{"inputs element not table", `inputs=["marker"]`, badList},
		{"over max inputs", makeInputs(contract.MaxInputs + 1), badList},
		{"unknown plain key", `inputs=[{name="risk",description="d",extra="marker"}]`, "unknown key extra" + where1},
		{"unknown hidden key", `inputs=[{name="risk",description="d",Name="marker"}]`, "unknown key" + where1 + ", not shown because of its form"},
		{"missing name", `inputs=[{description="marker"}]`, "key name is missing" + where1},
		{"non-string name", `inputs=[{name=7,description="d"}]`, badName},
		{"invalid alias name", `inputs=[{name="Marker",description="d"}]`, badName},
		{"collides with handle", `inputs=[{name="handle",description="d"}]`, badName},
		{"collides with paths", `inputs=[{name="paths",description="d"}]`, badName},
		{"collides with inputs", `inputs=[{name="inputs",description="d"}]`, badName},
		{"duplicate name", `inputs=[{name="risk",description="d"},{name="risk",description="marker"}]`, "key name" + where2 + " repeats an earlier name"},
		{"missing description", `inputs=[{name="risk"}]`, "key description is missing" + where1},
		{"non-string description", `inputs=[{name="risk",description=7}]`, badDesc},
		{"blank description", `inputs=[{name="risk",description="   "}]`, badDesc},
		{"tab in description", `inputs=[{name="risk",description="a\tmarker"}]`, badDesc},
		{"newline in description", `inputs=[{name="risk",description="a\nmarker"}]`, badDesc},
		{"overlong description", fmt.Sprintf(`inputs=[{name="risk",description=%q}]`, "marker"+strings.Repeat("x", 495)), badDesc},
		{"non-bool required", `inputs=[{name="risk",description="d",required="marker"}]`, "key required" + where1 + " must be true or false"},
		{"non-bool many", `inputs=[{name="risk",description="d",many="marker"}]`, "key many" + where1 + " must be true or false"},
		{"list value with single", `inputs=[{name="risk",description="d",value=["marker"]}]`, badOne},
		{"blank single value", `inputs=[{name="risk",description="d",value="  "}]`, badOne},
		{"overlong single value", fmt.Sprintf(`inputs=[{name="risk",description="d",value=%q}]`, "marker"+strings.Repeat("x", 3995)), badOne},
		{"non-string single value", `inputs=[{name="risk",description="d",value=7}]`, badOne},
		{"single value with many", `inputs=[{name="risk",description="d",many=true,value="marker"}]`, badMany},
		{"empty list with many", `inputs=[{name="risk",description="d",many=true,value=[]}]`, badMany},
		{"mixed list with many", `inputs=[{name="risk",description="d",many=true,value=["marker",7]}]`, badMany},
		{"blank item with many", `inputs=[{name="risk",description="d",many=true,value=["marker"," "]}]`, badMany},
		{"too many items", `inputs=[{name="risk",description="d",many=true,value=[` + strings.Join(vals, ",") + `]}]`, badMany},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(tc.rest)
			if cfg != nil || err == nil || err.Error() != tc.want || strings.Contains(strings.ToLower(err.Error()), "marker") {
				t.Fatalf("got cfg=%+v err=%v, want %q", cfg, err, tc.want)
			}
		})
	}
}
