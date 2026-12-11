package policy

import (
	"encoding/xml"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestADMX checks the shipped Group Policy template against the reader: every value
// the reader knows is in the template under the key it reads, recommended ones only
// where the reader takes a recommended value, lists with the switch and subkey Read
// expects, and every string and presentation the template names exists.
func TestADMX(t *testing.T) {
	type elem struct {
		XMLName     xml.Name
		ID          string `xml:"id,attr"`
		Key         string `xml:"key,attr"`
		ValueName   string `xml:"valueName,attr"`
		ValuePrefix string `xml:"valuePrefix,attr"`
	}
	var admx struct {
		Policies []struct {
			Name         string `xml:"name,attr"`
			Class        string `xml:"class,attr"`
			Display      string `xml:"displayName,attr"`
			Explain      string `xml:"explainText,attr"`
			Presentation string `xml:"presentation,attr"`
			Key          string `xml:"key,attr"`
			ValueName    string `xml:"valueName,attr"`
			Elements     []elem `xml:"elements>list"`
			Texts        []elem `xml:"elements>text"`
		} `xml:"policies>policy"`
	}
	var adml struct {
		Strings []struct {
			ID string `xml:"id,attr"`
		} `xml:"resources>stringTable>string"`
		Pres []struct {
			ID string `xml:"id,attr"`
		} `xml:"resources>presentationTable>presentation"`
	}
	read := func(p string, v any) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := xml.Unmarshal(b, v); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
	read("../../dist/admx/hyperbutler.admx", &admx)
	read("../../dist/admx/en-US/hyperbutler.adml", &adml)
	var strs, pres []string
	for _, s := range adml.Strings {
		strs = append(strs, s.ID)
	}
	for _, p := range adml.Pres {
		pres = append(pres, p.ID)
	}
	ref := func(s string) string { return strings.TrimSuffix(strings.TrimPrefix(s, "$(string."), ")") }

	lists := []string{NameRegistryAllowList, NameRegistryMirrors, NameInsecureRegistries}
	seen := map[string]bool{}
	for _, p := range admx.Policies {
		rec := strings.HasSuffix(p.Name, "_Recommended")
		name := strings.TrimSuffix(p.Name, "_Recommended")
		seen[p.Name] = true
		want := `Software\Policies\hyperbutler`
		if rec {
			want += `\Recommended`
			if !recommended(name) {
				t.Errorf("%s: the reader takes no recommended value of it", p.Name)
			}
		}
		if !strings.EqualFold(p.Key, want) || p.Class != "Machine" {
			t.Errorf("%s: key %q class %q", p.Name, p.Key, p.Class)
		}
		for _, s := range []string{ref(p.Display), ref(p.Explain)} {
			if !slices.Contains(strs, s) {
				t.Errorf("%s: no string %q", p.Name, s)
			}
		}
		if p.Presentation != "" && !slices.Contains(pres, strings.TrimSuffix(strings.TrimPrefix(p.Presentation, "$(presentation."), ")")) {
			t.Errorf("%s: no presentation", p.Name)
		}
		if slices.Contains(lists, name) {
			if p.ValueName != name || len(p.Elements) != 1 || !strings.EqualFold(p.Elements[0].Key, want+`\`+name) || p.Elements[0].ValuePrefix != "" {
				t.Errorf("%s: list wiring %+v %+v", p.Name, p.ValueName, p.Elements)
			}
		}
		for _, e := range p.Texts {
			if e.ValueName != name {
				t.Errorf("%s: text writes %q", p.Name, e.ValueName)
			}
		}
	}
	for _, n := range []string{NameRegistryAllowList, NameRegistryMirrors, NameInsecureRegistries, NameProxyHTTP, NameProxyHTTPS,
		NameProxyNoProxy, NameImportWindowsCA, NameBlockImageLoad, NameDisableSandbox, NameDisableUpdateCheck} {
		if !seen[n] {
			t.Errorf("no policy %s in the template", n)
		}
		if recommended(n) && !seen[n+"_Recommended"] {
			t.Errorf("no recommended policy %s in the template", n)
		}
	}
}
