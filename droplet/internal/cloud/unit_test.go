package cloud

import (
	"bytes"
	"encoding/json"
	"math"
	"math/rand/v2"
	"net"
	"strings"
	"syscall"
	"testing"
)

func TestIsValidRoomID(t *testing.T) {
	for id, want := range map[string]bool{
		"":                        false,
		"123":                     true,
		"123.0":                   true,
		"-123":                    true,
		"@p4-project.sb3":         true,
		strings.Repeat("a", 999):  true,
		strings.Repeat("a", 1000): false,
		strings.Repeat("☁", 999):  true,
		strings.Repeat("☁", 1000): false,
		strings.Repeat("😀", 499):  true,
		strings.Repeat("😀", 500):  false,
	} {
		if got := isValidRoomID(id); got != want {
			t.Errorf("isValidRoomID(%.20q...) = %v", id, got)
		}
	}
}

func TestIsValidVariableName(t *testing.T) {
	for name, want := range map[string]bool{
		"☁ Foo": true,
		"☁ this is a pretty long variable name but not too long": true,
		"☁ 123":                                 true,
		" ☁ 123":                                false,
		"☁ null":                                true,
		"null":                                  false,
		"☁":                                     false,
		"☁ ":                                    false,
		"☁ " + strings.Repeat("e", 10000):       false,
		"☁ " + strings.Repeat("e", 1022):        true,
		"☁ " + strings.Repeat("e", 1023):        false,
		"☁ " + strings.Repeat("☁", 1022):        true,
		"☁ " + strings.Repeat("☁", 1023):        false,
		":cloud: Foo":                           true,
		":cloud: 123":                           true,
		" :cloud: 123":                          false,
		":cloud: null":                          true,
		":cloud:":                               false,
		":cloud: ":                              false,
		":cloud: " + strings.Repeat("e", 10000): false,
		"":                                      false,
	} {
		if got := isValidVariableName(name); got != want {
			t.Errorf("isValidVariableName(%.30q) = %v", name, got)
		}
	}
}

func TestIsValidValueString(t *testing.T) {
	valid := []string{"", "-2500", "2500", "-0.0", "-0.12", "-0", "0.0", "0.1", "0", "1", "4.00", "4.", "-4.", "-4", "-4.0",
		"-4.000000", ".32", "-.32", "-777777.44", "00003.3330000", "-00003.3330000",
		"-" + strings.Repeat("1", 100) + "." + strings.Repeat("1", 100), strings.Repeat("1", 100000),
		"121121038464634514854524245338529813421560282228134215602822281342156028222818421560282228290310010102131342156028222813421560282228"}
	invalid := []string{"{}", "[object Object]", "[]", "true", "false", "null", "undefined", "Infinity", "-Infinity", "NaN",
		"abcde", "☁", " ", ".", ". ", " .", "..", "-", "-.", "--", "- ", " -", "4-", "4 ", " 4", "4..00", "4.0-0", "-4.000000.",
		"-4.000000.0", "--4", "3..3", "0x03", "-0x03", "3n", "1,000", "1e+100", "4.983873181796813e+128", "01e+100",
		"1e+10", "1e1", "1E1", "-1e+10", "/", ":", strings.Repeat("1", 100001), strings.Repeat("1", 1000000)}
	for _, v := range valid {
		if !isValidValueString([]byte(v)) {
			t.Errorf("%.40q should be valid", v)
		}
	}
	for _, v := range invalid {
		if isValidValueString([]byte(v)) {
			t.Errorf("%.40q should be invalid", v)
		}
	}
}

func TestUsernames(t *testing.T) {
	for name, want := range map[string]bool{
		"":                      false,
		"a":                     true,
		"TestMuffin":            true,
		"player123456":          true,
		"abc_DEF-123":           true,
		"12345678901234567890":  true,
		"123456789012345678901": false,
		"has space":             false,
		"emoji☁":                false,
		"a.b":                   false,
	} {
		if got := isValidUsernameSyntax(name); got != want {
			t.Errorf("isValidUsernameSyntax(%q) = %v", name, got)
		}
	}
	for name, want := range map[string]bool{"player": true, "player1": true, "PLAYER123456789": true, "player1234567890": false, "playerx": false, "scratchattach": true, "bob": false} {
		if got := isGeneratedUsername(name); got != want {
			t.Errorf("isGeneratedUsername(%q) = %v", name, got)
		}
	}
}

func TestAppendJSNumber(t *testing.T) {
	// Expected values are what `String(x)` prints in JavaScript.
	for _, c := range []struct {
		f    float64
		want string
	}{
		{0, "0"}, {math.Copysign(0, -1), "0"}, {1, "1"}, {-1, "-1"}, {100, "100"}, {1.5, "1.5"}, {-2500, "-2500"},
		{0.1, "0.1"}, {0.000001, "0.000001"}, {0.0000001, "1e-7"}, {1.5e-7, "1.5e-7"}, {123456789, "123456789"},
		{1e21, "1e+21"}, {1e20, "100000000000000000000"}, {123456789012345680000, "123456789012345680000"},
		{1.2345e25, "1.2345e+25"}, {1e100, "1e+100"}, {-1e-100, "-1e-100"}, {-1.5e-101, "-1.5e-101"},
		{4.983873181796813e+128, "4.983873181796813e+128"}, {3.2959163851126096e+128, "3.2959163851126096e+128"},
		{0.30000000000000004, "0.30000000000000004"}, {5e-324, "5e-324"}, {1.7976931348623157e308, "1.7976931348623157e+308"},
		{9007199254740993, "9007199254740992"}, {0.00001234, "0.00001234"}, {123.456, "123.456"}, {1e-6, "0.000001"},
		{12345.6789e-10, "0.00000123456789"}, {999999999999999900000, "999999999999999900000"},
	} {
		if got := string(appendJSNumber(nil, c.f)); got != c.want {
			t.Errorf("%g: got %s, want %s", c.f, got, c.want)
		}
	}
}

func TestAppendJSONString(t *testing.T) {
	for _, s := range []string{"", "☁ foo", "a\"b\\c", "tab\there", "nl\nx", "\x00\x01\x1f", "  ", "😀", "</script>", "\b\f\r", "\x7f"} {
		got := string(appendJSONString(nil, s))
		var back string
		if err := json.Unmarshal([]byte(got), &back); err != nil || back != s {
			t.Errorf("%q encoded as %s does not round trip", s, got)
		}
	}
	// Exactly what JSON.stringify produces.
	if got := string(appendJSONString(nil, "a\"\\\b\f\n\r\t\x01\x1f</> 😀")); got != `"a\"\\\b\f\n\r\t\u0001\u001f</>`+" 😀"+`"` {
		t.Errorf("got %s", got)
	}
}

func TestParseMessage(t *testing.T) {
	m, ok := parseMessage([]byte(` {"method":"set","user":"x","project_id":123,"name":"☁ a","value":"1","extra":{"a":[1,2,{"b":null}],"c":true}} ` + "\n"))
	if !ok || !m.method.stringEquals("set") || string(m.projectID.raw) != "123" || m.projectID.kind != kindNumber ||
		string(m.name.raw) != `"☁ a"` || string(m.value.raw) != `"1"` || m.user.kind != kindString {
		t.Fatalf("bad parse: %+v %v", m, ok)
	}
	m, ok = parseMessage([]byte(`{"method":"a","method":"b","name":"x"}`))
	if !ok || !m.method.stringEquals("b") || !m.name.stringEquals("x") {
		t.Fatalf("bad parse: %+v %v", m, ok)
	}
	m, ok = parseMessage([]byte(`{"method":"set"}`))
	if !ok || !m.method.stringEquals("set") {
		t.Fatal("escaped value")
	}
	if _, ok := parseMessage([]byte(`{}`)); !ok {
		t.Fatal("empty object is valid JSON")
	}
	for _, bad := range []string{``, ` `, `null`, `5`, `"x"`, `[]`, `[{"method":"set"}]`, `{`, `{"a"}`, `{"a":}`, `{"a":1,}`, `{,}`,
		`{"a":1}x`, `{"a":1}{"b":2}`, `{'a':1}`, `{a:1}`, `{"a":01}`, `{"a":1.}`, `{"a":.5}`, `{"a":+1}`, `{"a":1e}`, `{"a":-}`,
		`{"a":"\x"}`, `{"a":"\u12"}`, `{"a":"\u12G4"}`, "{\"a\":\"\n\"}", `{"a":"unterminated}`, `{"a":tru}`, `{"a":nul}`,
		`{"a":[1,]}`, `{"a":[1 2]}`, `{"a":{"b"}}`, `{"a":NaN}`, `{"a":Infinity}`, `{"a":undefined}`, `{"a":1 "b":2}`,
		`{"a":` + strings.Repeat("[", 100) + strings.Repeat("]", 100) + `}`} {
		if _, ok := parseMessage([]byte(bad)); ok {
			t.Errorf("%.40q should not parse", bad)
		}
	}
}

func TestParseMessageDifferential(t *testing.T) {
	r := rand.New(rand.NewPCG(42, 42))
	pieces := []string{`{`, `}`, `[`, `]`, `:`, `,`, `"`, `"a"`, `"method"`, `"set"`, `1`, `-`, `0`, `.5`, `1.5`, `e`, `E+3`, `true`, `false`, `null`,
		` `, "\n", `\`, `\n`, `é`, `\u`, `"value"`, `"☁ x"`, `tru`, `"name":"x"`, `{"a":1}`, `[1,2]`, `-0`, `1e5`, `01`}
	agree := 0
	for i := 0; i < 200000; i++ {
		var sb strings.Builder
		sb.WriteString("{")
		for n := r.IntN(8); n > 0; n-- {
			sb.WriteString(pieces[r.IntN(len(pieces))])
		}
		if r.IntN(4) != 0 {
			sb.WriteString("}")
		}
		text := sb.String()
		_, got := parseMessage([]byte(text))
		var v map[string]any
		want := json.Unmarshal([]byte(text), &v) == nil
		if got != want {
			t.Fatalf("%q: parseMessage says %v, encoding/json says %v", text, got, want)
		}
		if got {
			agree++
		}
	}
	if agree < 1000 {
		t.Fatalf("only %d valid samples; generator is too weak", agree)
	}
}

func FuzzParseMessage(f *testing.F) {
	f.Add([]byte(`{"method":"set","name":"☁ x","value":"1"}`))
	f.Add([]byte(`{"a":[1,{"b":"é"}],"c":-1.5e+3}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, got := parseMessage(data)
		var v map[string]any
		err := json.Unmarshal(data, &v)
		want := err == nil && v != nil
		// encoding/json is lenient about invalid UTF-8 and accepts deeper nesting.
		if got && !want {
			t.Fatalf("%q: accepted, but encoding/json says %v", data, err)
		}
	})
}

func TestValueJSON(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
		ok   bool
	}{
		{`"123"`, `"123"`, true}, {`""`, `""`, true}, {`"00.50"`, `"00.50"`, true}, {`"12"`, `"12"`, true},
		{`"abc"`, ``, false}, {`"1\n"`, ``, false}, {`123`, `123`, true}, {`1.0`, `1`, true}, {`1e2`, `100`, true},
		{`-0`, `0`, true}, {`1.50`, `1.5`, true}, {`1e400`, ``, false}, {`-1e400`, ``, false}, {`1e-400`, `0`, true},
		{`true`, ``, false}, {`null`, ``, false}, {`{}`, ``, false}, {`[1]`, ``, false},
		{`12345678901234567890123`, `1.2345678901234568e+22`, true},
	} {
		m, ok := parseMessage([]byte(`{"value":` + c.in + `}`))
		if !ok {
			t.Fatalf("%s did not parse", c.in)
		}
		got, ok := valueJSON(nil, m.value)
		if ok != c.ok || string(got) != c.want {
			t.Errorf("%s: got %q %v, want %q %v", c.in, got, ok, c.want, c.ok)
		}
	}
	if _, ok := valueJSON(nil, field{}); ok {
		t.Error("missing value should be invalid")
	}
}

func TestRoomIDFromField(t *testing.T) {
	for in, want := range map[string]string{
		`"123"`: "123", `123`: "123", `1e3`: "1000", `1.5`: "1.5", `"a\nb"`: "a\nb", `"☁"`: "☁", `"undefined"`: "undefined",
	} {
		m, _ := parseMessage([]byte(`{"project_id":` + in + `}`))
		if got, ok := roomIDFromField(m.projectID); !ok || got != want {
			t.Errorf("%s: got %q %v", in, got, ok)
		}
	}
	for _, in := range []string{`true`, `false`, `null`, `{}`, `[1]`, `1e999`, `-1e999`} {
		m, _ := parseMessage([]byte(`{"project_id":` + in + `}`))
		if _, ok := roomIDFromField(m.projectID); ok {
			t.Errorf("%s should be rejected", in)
		}
	}
	if _, ok := roomIDFromField(field{}); ok {
		t.Error("a missing project_id should be rejected")
	}
}

func BenchmarkParseSet(b *testing.B) {
	data := []byte(`{"method":"set","user":"player123456","project_id":"1234567890","name":"☁ some variable","value":"` + strings.Repeat("1234567890", 27) + `"}` + "\n")
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m, ok := parseMessage(data)
		if !ok || !m.method.stringEquals("set") {
			b.Fatal()
		}
		if _, ok := valueJSON(nil, m.value); !ok {
			b.Fatal()
		}
	}
}

func decodeLiteral(t *testing.T, literal string) string {
	t.Helper()
	m, ok := parseMessage([]byte(`{"name":` + literal + `}`))
	if !ok {
		t.Fatalf("%s did not parse", literal)
	}
	return decodeJSONString(m.name)
}

func TestDecodeJSONString(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 7))
	pieces := []string{`a`, `é`, `☁ `, `😀`, `\"`, `\\`, `\/`, `\b`, `\f`, `\n`, `\r`, `\t`, `\u0041`, `\u00e9`, `\u2601`,
		`\ud83d\ude00`, `\uD83D\uDE00`, `\u0000`, `\uffff`, `\uFfFd`}
	for i := 0; i < 20000; i++ {
		var sb strings.Builder
		sb.WriteString(`"`)
		for n := r.IntN(6); n > 0; n-- {
			sb.WriteString(pieces[r.IntN(len(pieces))])
		}
		sb.WriteString(`"`)
		var want string
		if err := json.Unmarshal([]byte(sb.String()), &want); err != nil {
			t.Fatal(err)
		}
		if got := decodeLiteral(t, sb.String()); got != want {
			t.Fatalf("%s: got %q, want %q", sb.String(), got, want)
		}
	}

	seen := map[string]string{}
	for _, lit := range []string{`"\ud800"`, `"\ud83d"`, `"\ud83e"`, `"\udc00"`, `"\udfff"`, `"\ufffd"`, `"\ud800\ud800"`,
		`"\udc00\ud800"`, `"\ud800x"`, `"\ud800\u0041"`, `"x\ud83d\ud83d\ude00"`} {
		got := decodeLiteral(t, lit)
		if other, dup := seen[got]; dup {
			t.Errorf("%s and %s decode to the same string", lit, other)
		}
		seen[got] = lit
		want := strings.NewReplacer(`\ufffd`, "\ufffd", `\u0041`, "A", `\ud83d\ude00`, "😀").Replace(lit)
		if back := string(appendJSONString(nil, got)); back != want {
			t.Errorf("%s was written back as %s, want %s", lit, back, want)
		}
	}
	if n := utf16Len(decodeLiteral(t, `"a\ud800😀"`)); n != 4 {
		t.Errorf("utf16Len = %d, want 4", n)
	}
}

func TestLogEscapesControlCharacters(t *testing.T) {
	var out bytes.Buffer
	l := NewLogger(&out, LevelInfo)
	l.Info("[room\n[2099-01-01T00:00:00.000Z] error: forged\r\x1b[31m\u009b\u2028\x7f\xff ☁ é] ", "ok")
	got := out.String()
	want := `[room\u000a[2099-01-01T00:00:00.000Z] error: forged\u000d\u001b[31m\u009b\u2028\u007f\xff ☁ é] ok` + "\n"
	if i := strings.Index(got, "] info: "); i < 0 || got[i+len("] info: "):] != want {
		t.Errorf("got %q", got)
	}
}

func TestSocketErrorTextHasNoAddresses(t *testing.T) {
	err := &net.OpError{
		Op:     "read",
		Net:    "tcp",
		Source: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 9080},
		Addr:   &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 51234},
		Err:    syscall.EHOSTUNREACH,
	}
	got := socketErrorText(err)
	if strings.Contains(got, "192.0.2.7") || strings.Contains(got, "10.0.0.1") {
		t.Fatalf("socketErrorText leaked an address: %q", got)
	}
	if got != "read: "+syscall.EHOSTUNREACH.Error() {
		t.Fatalf("socketErrorText = %q", got)
	}
}
