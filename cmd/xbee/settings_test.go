package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"samuelks.com/xbee"
)

func TestSettingTextRoundTrips(t *testing.T) {
	tests := []struct {
		name string
		text string
	}{
		{name: "NI", text: "primary"},
		{name: "ID", text: "0x187ff01cd3eff6ad"},
		{name: "SC", text: "0xffff"},
		{name: "DD", text: "0x00030000"},
		{name: "NT", text: "60"},
		{name: "CR", text: "3"},
		{name: "SD", text: "3"},
		{name: "AR", text: "255"},
		{name: "EE", text: "true"},
		{name: "EO", text: "SendUnsecureKeyOTA|UseTrustCenter"},
		{name: "NO", text: "None"},
		{name: "AP", text: "1"},
		{name: "BD", text: "115200"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, ok := findSetting(tt.name)
			if !ok {
				t.Fatalf("unknown setting %q", tt.name)
			}
			val, err := s.parseValue(tt.text)
			if err != nil {
				t.Fatalf("parseValue(%q) error = %v", tt.text, err)
			}
			raw := s.encodeValue(val)
			decoded, err := s.decodeValue(raw)
			if err != nil {
				t.Fatalf("decodeValue(%x) error = %v", raw, err)
			}
			if got := s.formatValue(decoded); got != tt.text {
				t.Fatalf("round trip = %q, want %q", got, tt.text)
			}
		})
	}
}

func TestBaudParsing(t *testing.T) {
	s, ok := findSetting("BD")
	if !ok {
		t.Fatal("BD not found")
	}
	tests := []struct {
		text  string
		rate  uint64
		frame []byte
	}{
		{text: "4", rate: 19200, frame: []byte{0, 0, 0, 4}},
		{text: "9600", rate: 9600, frame: []byte{0, 0, 0, 3}},
		{text: "115200", rate: 115200, frame: []byte{0, 0, 0, 7}},
		{text: "134", rate: 134, frame: []byte{0, 0, 0, 134}},
	}
	for _, tt := range tests {
		val, err := s.parseValue(tt.text)
		if err != nil {
			t.Fatalf("parseValue(%q) error = %v", tt.text, err)
		}
		if val.(uint64) != tt.rate {
			t.Fatalf("parseValue(%q) = %d, want %d", tt.text, val, tt.rate)
		}
		if raw := s.encodeValue(val); !bytes.Equal(raw, tt.frame) {
			t.Fatalf("encodeValue(%q) = %x, want %x", tt.text, raw, tt.frame)
		}
		decoded, err := s.decodeValue(tt.frame)
		if err != nil {
			t.Fatalf("decodeValue(%x) error = %v", tt.frame, err)
		}
		if got := s.formatValue(decoded); got != s.formatValue(tt.rate) {
			t.Fatalf("decode %x = %s, want %s", tt.frame, got, s.formatValue(tt.rate))
		}
	}
	// A one-byte index response decodes to the same rate as the 4-byte form.
	short, err := s.decodeValue([]byte{3})
	if err != nil || s.formatValue(short) != "9600" {
		t.Fatalf("decodeValue([3]) = (%v, %v), want 9600", short, err)
	}
}

func TestSettingRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name, text, want string
	}{
		{name: "NI", text: strings.Repeat("x", 21), want: "at most 20 bytes"},
		{name: "NI", text: "bad\nid", want: "printable ASCII"},
		{name: "ID", text: "zz", want: "hexadecimal bytes"},
		{name: "ID", text: "0x1", want: "hexadecimal bytes"},
		{name: "NT", text: "10", want: "between 32 and 255"},
		{name: "NT", text: "300", want: "between 32 and 255"},
		{name: "NT", text: "abc", want: "decimal number"},
		{name: "CR", text: "0", want: "between 1 and 63"},
		{name: "SD", text: "8", want: "between 0 and 7"},
		{name: "EE", text: "yes", want: "0, 1, true, or false"},
		{name: "EO", text: "Bogus", want: "no option"},
		{name: "AP", text: "256", want: "between 0 and 255"},
		{name: "BD", text: "100", want: "standard rate"},
		{name: "KY", text: "0011", want: "16 bytes or 0"},
		{name: "NK", text: "zz", want: "hexadecimal bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/"+tt.text, func(t *testing.T) {
			s, ok := findSetting(tt.name)
			if !ok {
				t.Fatalf("unknown setting %q", tt.name)
			}
			if _, err := s.parseValue(tt.text); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseValue(%q) error = %v, want substring %q", tt.text, err, tt.want)
			}
		})
	}
}

func TestBitfieldUnknownBitsFallBackToNumber(t *testing.T) {
	s, _ := findSetting("EO")
	decoded, err := s.decodeValue([]byte{4})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.formatValue(decoded); got != "4" {
		t.Fatalf("unknown-bit format = %q, want 4", got)
	}
	// The numeric form parses back to the same value.
	val, err := s.parseValue("4")
	if err != nil {
		t.Fatal(err)
	}
	if val.(uint64) != 4 {
		t.Fatalf("parseValue(4) = %d, want 4", val)
	}
}

func TestFindSettingIsCaseInsensitive(t *testing.T) {
	s, ok := findSetting("ni")
	if !ok || s.name != "NI" {
		t.Fatalf("findSetting(ni) = (%v, %v), want NI", s, ok)
	}
	if _, ok := findSetting("ZZ"); ok {
		t.Fatal("findSetting(ZZ) found a setting")
	}
}

func TestValidateGetNames(t *testing.T) {
	want, err := validateGetNames([]string{"ni", "ID"})
	if err != nil {
		t.Fatalf("validateGetNames() error = %v", err)
	}
	if len(want) != 2 || want[0].name != "NI" || want[1].name != "ID" {
		t.Fatalf("validateGetNames() = %v", want)
	}
	if _, err := validateGetNames([]string{"KY"}); err == nil || !strings.Contains(err.Error(), "write-only") {
		t.Fatalf("validateGetNames(KY) error = %v, want write-only failure", err)
	}
	if _, err := validateGetNames([]string{"NI", "ZZ"}); err == nil || !strings.Contains(err.Error(), "unknown settings ZZ") {
		t.Fatalf("validateGetNames(NI, ZZ) error = %v, want unknown failure", err)
	}
}

func TestValidateSetInput(t *testing.T) {
	if _, _, raw, err := validateSetInput("KY", "0", false); err != nil || len(raw) != 0 {
		t.Fatalf("validateSetInput(KY, 0) = (%x, %v), want the zero key", raw, err)
	}
	if _, _, _, err := validateSetInput("AP", "1", false); err != nil {
		t.Fatalf("validateSetInput(AP, 1) error = %v", err)
	}
	if _, _, _, err := validateSetInput("AP", "0", false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("validateSetInput(AP, 0) error = %v, want --force failure", err)
	}
	if _, _, _, err := validateSetInput("AP", "2", false); err == nil || !strings.Contains(err.Error(), "escaped framing") {
		t.Fatalf("validateSetInput(AP, 2) error = %v, want escaped-framing hint", err)
	}
	if _, _, _, err := validateSetInput("AP", "2", true); err != nil {
		t.Fatalf("validateSetInput(AP, 2, force) error = %v", err)
	}
	if _, _, _, err := validateSetInput("VR", "0x21a7", false); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("validateSetInput(VR) error = %v, want read-only failure", err)
	}
	if _, _, _, err := validateSetInput("ZZ", "x", false); err == nil || !strings.Contains(err.Error(), "unknown setting") {
		t.Fatalf("validateSetInput(ZZ) error = %v, want unknown failure", err)
	}
}

func TestJSONCodec(t *testing.T) {
	nt, _ := findSetting("NT")
	ee, _ := findSetting("EE")
	id, _ := findSetting("ID")
	ap, _ := findSetting("AP")

	text, err := jsonText(nt, []byte("60"))
	if err != nil || text != "60" {
		t.Fatalf("jsonText(NT, 60) = (%q, %v)", text, err)
	}
	if _, err := jsonText(nt, []byte(`"60"`)); err == nil || !strings.Contains(err.Error(), "JSON number") {
		t.Fatalf("jsonText(NT, \"60\") error = %v, want number failure", err)
	}
	text, err = jsonText(ee, []byte("true"))
	if err != nil || text != "true" {
		t.Fatalf("jsonText(EE, true) = (%q, %v)", text, err)
	}
	if _, err := jsonText(ee, []byte(`"true"`)); err == nil || !strings.Contains(err.Error(), "JSON boolean") {
		t.Fatalf("jsonText(EE, \"true\") error = %v, want boolean failure", err)
	}
	text, err = jsonText(id, []byte(`"0x1234"`))
	if err != nil || text != "0x1234" {
		t.Fatalf("jsonText(ID) = (%q, %v)", text, err)
	}
	text, err = jsonText(ap, []byte(`"1"`))
	if err != nil || text != "1" {
		t.Fatalf("jsonText(AP) = (%q, %v)", text, err)
	}

	if got := jsonValue(nt, uint64(60)).(uint64); got != 60 {
		t.Fatalf("jsonValue(NT) = %d", got)
	}
	if got := jsonValue(ee, true).(bool); !got {
		t.Fatal("jsonValue(EE) = false")
	}
	if got := jsonValue(id, "0x1234").(string); got != "0x1234" {
		t.Fatalf("jsonValue(ID) = %q", got)
	}
}

func TestReadStdinValue(t *testing.T) {
	v, err := readStdinValue(strings.NewReader("  0123abcd  \n"))
	if err != nil || v != "0123abcd" {
		t.Fatalf("readStdinValue() = (%q, %v)", v, err)
	}
	if _, err := readStdinValue(strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "expected a value") {
		t.Fatalf("readStdinValue(empty) error = %v", err)
	}
}

type fakeATCall struct {
	cmd xbee.ATCommand
	val []byte
}

type fakeAT struct {
	mu        sync.Mutex
	calls     []fakeATCall
	responses map[xbee.ATCommand][]byte
	fail      map[xbee.ATCommand]error
}

func (f *fakeAT) AT(ctx context.Context, cmd xbee.ATCommand, val []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeATCall{cmd: cmd, val: append([]byte(nil), val...)})
	if err, ok := f.fail[cmd]; ok {
		return nil, err
	}
	if resp, ok := f.responses[cmd]; ok {
		return append([]byte(nil), resp...), nil
	}
	return nil, nil
}

func (f *fakeAT) callCmds() []xbee.ATCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmds := make([]xbee.ATCommand, len(f.calls))
	for i, c := range f.calls {
		cmds[i] = c.cmd
	}
	return cmds
}

func TestApplySetWritesAppliesThenReadsBack(t *testing.T) {
	ni, val, raw, err := validateSetInput("ni", "test-node", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAT{responses: map[xbee.ATCommand][]byte{ni.cmd: []byte("test-node")}}
	var out, errOut bytes.Buffer
	if err := applySet(context.Background(), fake, ni, val, raw, false, &out, &errOut); err != nil {
		t.Fatalf("applySet() error = %v", err)
	}
	want := []xbee.ATCommand{ni.cmd, atApplyChanges, ni.cmd}
	if !slices.Equal(fake.callCmds(), want) {
		t.Fatalf("calls = %v, want %v", fake.callCmds(), want)
	}
	if got := out.String(); got != "NI: test-node\n" {
		t.Fatalf("output = %q", got)
	}
	if errOut.Len() > 0 {
		t.Fatalf("unexpected warnings: %q", errOut.String())
	}
}

func TestApplySetWritesBeforeACAndWR(t *testing.T) {
	ni, val, raw, err := validateSetInput("NI", "test-node", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAT{responses: map[xbee.ATCommand][]byte{ni.cmd: []byte("test-node")}}
	if err := applySet(context.Background(), fake, ni, val, raw, true, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("applySet() error = %v", err)
	}
	want := []xbee.ATCommand{ni.cmd, atWrite, atApplyChanges, ni.cmd}
	if !slices.Equal(fake.callCmds(), want) {
		t.Fatalf("calls = %v, want %v", fake.callCmds(), want)
	}
}

func TestApplySetConnectionSettingsSkipReadback(t *testing.T) {
	bd, val, raw, err := validateSetInput("BD", "9600", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAT{}
	var out, errOut bytes.Buffer
	if err := applySet(context.Background(), fake, bd, val, raw, false, &out, &errOut); err != nil {
		t.Fatalf("applySet() error = %v", err)
	}
	want := []xbee.ATCommand{bd.cmd, atApplyChanges}
	if !slices.Equal(fake.callCmds(), want) {
		t.Fatalf("calls = %v, want %v", fake.callCmds(), want)
	}
	if !strings.Contains(out.String(), "reconnect with -b 9600") {
		t.Fatalf("output = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "Warning: BD") {
		t.Fatalf("warnings = %q", errOut.String())
	}
}

func TestApplySetKeySkipsReadbackAndWarns(t *testing.T) {
	ky, val, raw, err := validateSetInput("KY", "0", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAT{}
	var out, errOut bytes.Buffer
	if err := applySet(context.Background(), fake, ky, val, raw, false, &out, &errOut); err != nil {
		t.Fatalf("applySet() error = %v", err)
	}
	want := []xbee.ATCommand{ky.cmd, atApplyChanges}
	if !slices.Equal(fake.callCmds(), want) {
		t.Fatalf("calls = %v, want %v", fake.callCmds(), want)
	}
	if !strings.Contains(out.String(), "write-only") {
		t.Fatalf("output = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "network key in the clear") {
		t.Fatalf("warnings = %q", errOut.String())
	}
}

func TestApplySetACFailureReportsStagedValue(t *testing.T) {
	ni, val, raw, err := validateSetInput("NI", "test-node", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAT{
		responses: map[xbee.ATCommand][]byte{ni.cmd: []byte("test-node")},
		fail:      map[xbee.ATCommand]error{atApplyChanges: errors.New("boom")},
	}
	err = applySet(context.Background(), fake, ni, val, raw, false, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "staged") {
		t.Fatalf("applySet() error = %v, want staged-value report", err)
	}
}

func TestApplySetWRFailureStillApplies(t *testing.T) {
	ni, val, raw, err := validateSetInput("NI", "test-node", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAT{
		responses: map[xbee.ATCommand][]byte{ni.cmd: []byte("test-node")},
		fail:      map[xbee.ATCommand]error{atWrite: errors.New("nvm busy")},
	}
	var out, errOut bytes.Buffer
	err = applySet(context.Background(), fake, ni, val, raw, true, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "applied but not persisted") {
		t.Fatalf("applySet() error = %v, want not-persisted report", err)
	}
	want := []xbee.ATCommand{ni.cmd, atWrite, atApplyChanges, ni.cmd}
	if !slices.Equal(fake.callCmds(), want) {
		t.Fatalf("calls = %v, want %v", fake.callCmds(), want)
	}
	if !strings.Contains(out.String(), "NI: test-node") {
		t.Fatalf("output = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "Warning: could not persist") {
		t.Fatalf("warnings = %q", errOut.String())
	}
}

func TestApplySettingsWritesAllThenAppliesOnce(t *testing.T) {
	ni, niVal, niRaw, err := validateSetInput("NI", "n1", false)
	if err != nil {
		t.Fatal(err)
	}
	nt, ntVal, ntRaw, err := validateSetInput("NT", "60", false)
	if err != nil {
		t.Fatal(err)
	}
	applies := []settingApply{{s: ni, val: niVal, raw: niRaw}, {s: nt, val: ntVal, raw: ntRaw}}

	for _, write := range []bool{false, true} {
		fake := &fakeAT{}
		var out bytes.Buffer
		if err := applySettings(context.Background(), fake, applies, nil, write, &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("applySettings(write=%t) error = %v", write, err)
		}
		want := []xbee.ATCommand{ni.cmd, nt.cmd, atApplyChanges}
		if write {
			want = []xbee.ATCommand{ni.cmd, nt.cmd, atWrite, atApplyChanges}
		}
		if !slices.Equal(fake.callCmds(), want) {
			t.Fatalf("calls = %v, want %v", fake.callCmds(), want)
		}
		if got := out.String(); got != "Applied 2 of 2 settings.\n" {
			t.Fatalf("output = %q", got)
		}
	}
}

func TestApplySettingsContinuesAfterFailure(t *testing.T) {
	ni, niVal, niRaw, err := validateSetInput("NI", "n1", false)
	if err != nil {
		t.Fatal(err)
	}
	nt, ntVal, ntRaw, err := validateSetInput("NT", "60", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAT{fail: map[xbee.ATCommand]error{nt.cmd: errors.New("rejected")}}
	applies := []settingApply{{s: ni, val: niVal, raw: niRaw}, {s: nt, val: ntVal, raw: ntRaw}}
	var out bytes.Buffer
	err = applySettings(context.Background(), fake, applies, nil, false, &out, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "1 setting(s) failed") {
		t.Fatalf("applySettings() error = %v, want failure report", err)
	}
	if got := out.String(); !strings.Contains(got, "Applied 1 of 2 settings.") || !strings.Contains(got, "failed NT: rejected") {
		t.Fatalf("output = %q", got)
	}
	// The successful write still reached the module before AC.
	want := []xbee.ATCommand{ni.cmd, nt.cmd, atApplyChanges}
	if !slices.Equal(fake.callCmds(), want) {
		t.Fatalf("calls = %v, want %v", fake.callCmds(), want)
	}
}

func TestParseSettingsFile(t *testing.T) {
	valid := `{"meta":{"serial":"0013a20040b1e174"},"settings":{"NT":60,"NI":"n1","EE":true,"ID":"0x1234"}}`
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	applies, meta, err := parseSettingsFile(path, nil, false)
	if err != nil {
		t.Fatalf("parseSettingsFile() error = %v", err)
	}
	if len(applies) != 4 {
		t.Fatalf("applies = %d entries, want 4", len(applies))
	}
	// Entries apply in sorted order.
	wantNames := []string{"EE", "ID", "NI", "NT"}
	for i, a := range applies {
		if a.s.name != wantNames[i] {
			t.Fatalf("applies[%d] = %s, want %s", i, a.s.name, wantNames[i])
		}
	}
	if meta["serial"] != "0013a20040b1e174" {
		t.Fatalf("meta = %v", meta)
	}
	nt := applies[3]
	if nt.val.(uint64) != 60 || !bytes.Equal(nt.raw, []byte{0x3c}) {
		t.Fatalf("NT apply = (%v, %x)", nt.val, nt.raw)
	}

	// stdin form.
	if _, _, err := parseSettingsFile("-", strings.NewReader(valid), false); err != nil {
		t.Fatalf("parseSettingsFile(stdin) error = %v", err)
	}
}

func TestParseSettingsFileRejectsInvalidEntries(t *testing.T) {
	invalid := `{"settings":{"ZZ":"x","VR":"0x21a7","NT":"60","AP":"0"}}`
	path := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(path, []byte(invalid), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := parseSettingsFile(path, nil, false)
	if err == nil {
		t.Fatal("parseSettingsFile() returned no error")
	}
	for _, want := range []string{"unknown setting", "read-only", "JSON number", "--force"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err, want)
		}
	}
	// --force lifts only the AP guard; the other errors remain.
	_, _, err = parseSettingsFile(path, nil, true)
	if err == nil || strings.Contains(err.Error(), "--force") {
		t.Fatalf("parseSettingsFile(force) error = %v", err)
	}
}

func TestParseSettingsFileRejectsEmptyAndMalformed(t *testing.T) {
	for name, content := range map[string]string{
		"empty":       `{"meta":{}}`,
		"malformed":   `{`,
		"bad setting": `{"settings":{"NI":42}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.json")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := parseSettingsFile(path, nil, false); err == nil {
				t.Fatal("parseSettingsFile() returned no error")
			}
		})
	}
}
