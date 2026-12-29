package testhistory

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"unicode"
)

func TestParseReport(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []Result
	}{
		{"pytest", `<?xml version="1.0"?><testsuites><testsuite name="pytest" tests="3"><testcase classname="test_a.TestX" name="test_1[a]" time="0.5"/><testcase classname="test_a" name="test_2" time="0.1"><failure message="x">boom &lt;</failure></testcase><testcase classname="test_a" name="test_3" time="0"><skipped/></testcase></testsuite></testsuites>`,
			[]Result{{Suite: "test_a.TestX", Name: "test_1[a]", Outcome: Passed, Seconds: .5}, {Suite: "test_a", Name: "test_2", Outcome: Failed, Seconds: .1}, {Suite: "test_a", Name: "test_3", Outcome: Skipped}}},
		{"node, no class on the test, suites nested", `<testsuites><testsuite name="outer"><testsuite name="inner"><testcase name="t" time="1,234.5"/></testsuite><testcase name="u"/></testsuite></testsuites>`,
			[]Result{{Suite: "inner", Name: "t", Outcome: Passed, Seconds: 1234.5}, {Suite: "outer", Name: "u", Outcome: Passed}}},
		{"Surefire's retry that passed", `<testsuite name="s"><testcase classname="C" name="t"><flakyFailure>x</flakyFailure></testcase><testcase classname="C" name="u"><failure/><rerunFailure/></testcase></testsuite>`,
			[]Result{{Suite: "C", Name: "t", Outcome: Flaky}, {Suite: "C", Name: "u", Outcome: Failed}}},
		{"a retry as the test again", `<testsuite><testcase classname="C" name="t"><failure/></testcase><testcase classname="C" name="t"/></testsuite>`,
			[]Result{{Suite: "C", Name: "t", Outcome: Flaky}}},
		{"go", `{"Action":"start","Package":"p"}
{"Action":"run","Package":"p","Test":"TestA"}
{"Action":"output","Package":"p","Test":"TestA","Output":"x\n"}
{"Action":"pass","Package":"p","Test":"TestA","Elapsed":0.2}
{"Action":"run","Package":"p","Test":"TestB"}
{"Action":"fail","Package":"p","Elapsed":1}
{"Action":"fail","Package":"q","Elapsed":2}`,
			[]Result{{Suite: "p", Name: "TestA", Outcome: Passed, Seconds: .2}, {Suite: "q", Name: "(package)", Outcome: Failed, Seconds: 2}, {Suite: "p", Name: "TestB", Outcome: Failed}}},
	} {
		got, err := parseReport(strings.NewReader(tc.in))
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, %v\nwant %+v", tc.name, got, err, tc.want)
		}
	}
	for _, in := range []string{"", "<html><body>testsuite</body></html>", `{"a":1}`, "x"} {
		if got, err := parseReport(strings.NewReader(in)); err == nil {
			t.Errorf("%q is a report: %v", in, got)
		}
	}
	// Cut short, as by a job that was killed: what there was counts.
	got, err := parseReport(strings.NewReader(`<testsuite name="s"><testcase name="t"/><testcase name="u"><fai`))
	if err == nil || len(got) != 1 || got[0].Name != "t" {
		t.Errorf("a cut report: %v, %v", got, err)
	}
}

// What a report says of any set of tests, in either format, is read back,
// and reading it twice changes nothing.
func TestReportsReadBack(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	name := func() string {
		return []string{"a", "b<&>\"'", "ü [x/y]", "T::c d", "日本"}[r.IntN(5)] + fmt.Sprint(r.IntN(1000))
	}
	for range 500 {
		want := map[[2]string]Outcome{}
		var x, g bytes.Buffer
		x.WriteString("<testsuites><testsuite name='s'>")
		for range 1 + r.IntN(20) {
			k := [2]string{name(), name()}
			if _, ok := want[k]; ok {
				continue
			}
			o := []Outcome{Passed, Failed, Skipped}[r.IntN(3)]
			want[k] = o
			x.WriteString(`<testcase classname="`)
			_ = xml.EscapeText(&x, []byte(k[0]))
			x.WriteString(`" name="`)
			_ = xml.EscapeText(&x, []byte(k[1]))
			x.WriteString(`">` + map[Outcome]string{Failed: "<failure>f</failure>", Skipped: "<skipped/>"}[o] + `</testcase>`)
			for _, a := range []string{"run", map[Outcome]string{Passed: "pass", Failed: "fail", Skipped: "skip"}[o]} {
				_ = json.NewEncoder(&g).Encode(map[string]string{"Action": a, "Package": k[0], "Test": k[1]})
			}
		}
		x.WriteString("</testsuite></testsuites>")
		for _, in := range [][]byte{x.Bytes(), g.Bytes()} {
			rs, err := parseReport(bytes.NewReader(in))
			if err != nil {
				t.Fatal(err)
			}
			got := map[[2]string]Outcome{}
			for _, x := range rs {
				got[[2]string{x.Suite, x.Name}] = x.Outcome
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("read %v\nwant %v\nfrom %s", got, want, in)
			}
		}
	}
}

func FuzzParseReport(f *testing.F) {
	f.Add([]byte(`<testsuite name="s"><testcase name="t" time="NaN"><failure/></testcase></testsuite>`))
	f.Add([]byte("{\"Action\":\"run\",\"Package\":\"p\",\"Test\":\"T\"}\n{\"Action\":\"fail\",\"Package\":\"p\"}"))
	f.Fuzz(func(t *testing.T, b []byte) {
		rs, _ := parseReport(bytes.NewReader(b))
		seen := map[[2]string]bool{}
		for _, r := range rs {
			k := [2]string{r.Suite, r.Name}
			if seen[k] || r.Name == "" || len(r.Name) > maxName || !(r.Seconds >= 0) || strings.ContainsFunc(r.Suite+r.Name+r.File, unicode.IsControl) {
				t.Fatalf("%+v", r)
			}
			seen[k] = true
		}
	})
}
