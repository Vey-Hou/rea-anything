package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func elfBytes(size int) string {
	return "\x7fELF\x02\x01\x01" + strings.Repeat("\x00", size)
}

func machoBytes(size int) string {
	return "\xcf\xfa\xed\xfe" + strings.Repeat("\x00", size)
}

func managedPE(magic uint16, directories int, count, rva, size uint32) string {
	data := make([]byte, 128+peHeaderBytes+64)
	copy(data, "MZ")
	binary.LittleEndian.PutUint32(data[peOffsetField:], 128)
	copy(data[128:], "PE\x00\x00")
	optional := data[128+peOptionalStart:]
	binary.LittleEndian.PutUint16(optional, magic)
	binary.LittleEndian.PutUint32(optional[directories-4:], count)
	binary.LittleEndian.PutUint32(optional[directories+cliDirectory*8:], rva)
	binary.LittleEndian.PutUint32(optional[directories+cliDirectory*8+4:], size)
	return string(data)
}

func peBytes(size int) string {
	data := make([]byte, 256+size)
	copy(data, "MZ")
	binary.LittleEndian.PutUint32(data[peOffsetField:], 128)
	copy(data[128:], "PE\x00\x00")
	return string(data)
}

func asarBytes(size int) string {
	data := make([]byte, 64+size)
	binary.LittleEndian.PutUint32(data, 4)
	binary.LittleEndian.PutUint32(data[4:], 40)
	copy(data[16:], `{"files":{}}`)
	return string(data)
}

func apkBytes(t *testing.T) string {
	return string(zipOf(t, entry{name: "AndroidManifest.xml"}, entry{name: "classes.dex", body: "dex"}))
}

func jarBytes(t *testing.T) string {
	return string(zipOf(t, entry{name: "META-INF/MANIFEST.MF"}, entry{name: "org/Main.class", body: "x"}))
}

func chooseFrom(t *testing.T, entries ...entry) (Choice, error) {
	t.Helper()
	limits := DefaultLimits()
	manifest, out, err := unpack(t, zipOf(t, entries...), limits)
	if err != nil {
		t.Fatal(err)
	}
	return Choose(out, manifest.Files)
}

func TestChoosesTheMainProgram(t *testing.T) {
	cases := map[string]struct {
		entries []entry
		want    string
		kind    string
	}{
		"electron app on macOS": {[]entry{
			{name: "Demo.app/Contents/MacOS/Demo", body: machoBytes(4000)},
			{name: "Demo.app/Contents/Frameworks/Demo Helper.app/Contents/MacOS/Demo Helper", body: machoBytes(9000)},
			{name: "Demo.app/Contents/Frameworks/Electron Framework.framework/Electron Framework", body: machoBytes(90000)},
			{name: "Demo.app/Contents/Resources/app.asar", body: asarBytes(2000)},
			{name: "Demo.app/Contents/Info.plist", body: "<plist/>"},
		}, "Demo.app/Contents/Resources/app.asar", KindASAR},
		"native mac app": {[]entry{
			{name: "Tool.app/Contents/MacOS/Tool", body: machoBytes(3000)},
			{name: "Tool.app/Contents/Frameworks/libbig.dylib", body: machoBytes(80000)},
			{name: "Tool.app/Contents/MacOS/crashpad_handler", body: machoBytes(6000)},
		}, "Tool.app/Contents/MacOS/Tool", KindMachO},
		"windows program with libraries": {[]entry{
			{name: "app/tool.exe", body: peBytes(2000)},
			{name: "app/huge.dll", body: peBytes(90000)},
			{name: "app/unins000.exe", body: peBytes(5000)},
			{name: "app/readme.txt", body: "hi"},
		}, "app/tool.exe", KindPE},
		"linux tarball layout": {[]entry{
			{name: "tool-1.0/bin/tool", body: elfBytes(5000)},
			{name: "tool-1.0/lib/libtool.so.1", body: elfBytes(50000)},
			{name: "tool-1.0/LICENSE", body: "MIT"},
		}, "tool-1.0/bin/tool", KindELF},
		"split android install": {[]entry{
			{name: "split_config.arm64_v8a.apk", body: apkBytes(t) + strings.Repeat("\x00", 0)},
			{name: "base.apk", body: apkBytes(t)},
			{name: "icon.png", body: "png"},
		}, "base.apk", KindAPK},
		"jar beside scripts": {[]entry{
			{name: "run.sh", body: "#!/bin/sh"},
			{name: "lib/app.jar", body: jarBytes(t)},
		}, "lib/app.jar", KindJAR},
		"bigger of two equal programs": {[]entry{
			{name: "a", body: elfBytes(100)},
			{name: "b", body: elfBytes(100000)},
		}, "b", KindELF},
		"path breaks an exact tie": {[]entry{
			{name: "zeta", body: elfBytes(100)},
			{name: "alpha", body: elfBytes(100)},
		}, "alpha", KindELF},
	}
	for name, tc := range cases {
		choice, err := chooseFrom(t, tc.entries...)
		if err != nil || choice.Primary.Path != tc.want || choice.Primary.Kind != tc.kind {
			t.Errorf("%s: chose %+v %v, want %s", name, choice.Primary, err, tc.want)
			continue
		}
		if choice.Candidates[0].Path != tc.want || len(choice.Candidates) > candidateShown || choice.Considered < len(choice.Candidates) {
			t.Errorf("%s: candidates %+v", name, choice.Candidates)
		}
	}
}

func TestArchiveWithoutAProgramIsAnError(t *testing.T) {
	_, err := chooseFrom(t, entry{name: "readme.txt", body: "hello"}, entry{name: "data.zip", body: string(zipOf(t, entry{name: "x", body: "y"}))}, entry{name: "fake.exe", body: "MZ but not really"})
	if !errors.Is(err, ErrNoProgram) {
		t.Fatalf("%v", err)
	}
}

func TestTypeComesFromContentNotTheName(t *testing.T) {
	choice, err := chooseFrom(t, entry{name: "holiday.jpg", body: elfBytes(500)}, entry{name: "setup.exe", body: "not a program at all"})
	if err != nil || choice.Primary.Path != "holiday.jpg" || choice.Considered != 1 {
		t.Fatalf("%+v %v", choice, err)
	}
}

func TestChoiceIsReportedAsAValidFinding(t *testing.T) {
	long := strings.Repeat("很长的目录名/", 30) + "tool"
	choice, err := chooseFrom(t,
		entry{name: long, body: elfBytes(900)},
		entry{name: "b", body: elfBytes(10)}, entry{name: "c", body: elfBytes(10)}, entry{name: "d", body: elfBytes(10)},
		entry{name: "e", body: elfBytes(10)}, entry{name: "f", body: elfBytes(10)}, entry{name: "g", body: elfBytes(10)},
	)
	if err != nil {
		t.Fatal(err)
	}
	found := choice.Finding
	if found.Category != "identity" || found.Confidence != "inferred" || found.Label == "" || utf8.RuneCountInString(found.Label) > 120 {
		t.Fatalf("%+v", found)
	}
	if utf8.RuneCountInString(found.Summary) > summaryRunes || !strings.Contains(found.Summary, "7 个文件") {
		t.Fatalf("summary %q", found.Summary)
	}
	if len(found.Evidence) < 1 || len(found.Evidence) > 8 {
		t.Fatalf("evidence items %d", len(found.Evidence))
	}
	for _, item := range found.Evidence {
		if item.Source == "" || utf8.RuneCountInString(item.Source) > sourceRunes || utf8.RuneCountInString(item.Detail) > 600 {
			t.Fatalf("%+v", item)
		}
	}
}

func TestCommandChoosesOrFailsAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.zip")
	if err := os.WriteFile(good, zipOf(t, entry{name: "bin/tool", body: elfBytes(100)}), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := run([]string{"-in", good, "-out", filepath.Join(dir, "out"), "-choose"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var printed struct {
		Format string `json:"format"`
		Choice Choice `json:"choice"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &printed); err != nil || printed.Format != FormatZIP || printed.Choice.Primary.Path != "bin/tool" {
		t.Fatalf("%s %v", stdout.String(), err)
	}
	empty := filepath.Join(dir, "empty.zip")
	if err := os.WriteFile(empty, zipOf(t, entry{name: "notes.txt", body: "nothing to analyze"}), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "none")
	if err := run([]string{"-in", empty, "-out", out, "-choose"}, &stdout, &stderr); !errors.Is(err, ErrNoProgram) {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("output kept after a failed choice: %v", err)
	}
}

func TestManagedProgramsAreToldApartFromNativeOnesByTheirHeaderNotTheirName(t *testing.T) {
	choice, err := chooseFrom(t,
		entry{name: "tool/native.dll", body: managedPE(pe32Magic, pe32Directories, 16, 0, 0)},
		entry{name: "tool/App.exe", body: managedPE(pe32Magic, pe32Directories, 16, 0x2008, 72)},
		entry{name: "tool/readme.txt", body: "hello"})
	if err != nil || choice.Primary.Kind != KindDotNet || choice.Primary.Path != "tool/App.exe" {
		t.Fatalf("%+v %v", choice.Primary, err)
	}
	for name, body := range map[string]string{
		"pe32+":           managedPE(pe32PlusMagic, pe32PlusDirectories, 16, 0x2000, 72),
		"no cli":          managedPE(pe32PlusMagic, pe32PlusDirectories, 16, 0, 0),
		"few directories": managedPE(pe32Magic, pe32Directories, 14, 0x2008, 72),
	} {
		choice, err := chooseFrom(t, entry{name: "a.exe", body: body})
		want := KindPE
		if name == "pe32+" {
			want = KindDotNet
		}
		if err != nil || choice.Primary.Kind != want {
			t.Errorf("%s: %+v %v", name, choice.Primary, err)
		}
	}
}

func sourceTree(count int) []entry {
	entries := make([]entry, 0, count)
	for i := 0; i < count; i++ {
		entries = append(entries, entry{name: fmt.Sprintf("app/core/module%d.py", i), body: "import os\n"})
	}
	return entries
}

func TestArchiveOfSourceCodeIsNotPassedOffAsItsHelperLibrary(t *testing.T) {
	helper := entry{name: "app/lib/libvoice-x86_64.so", body: elfBytes(4000)}
	if _, err := chooseFrom(t, append(sourceTree(sourceFilesThatMakeAnApp), helper, entry{name: "app/lib/libvoice-aarch64.so", body: elfBytes(3000)})...); !errors.Is(err, ErrSourceCode) {
		t.Fatalf("scripts with only helper libraries: %v", err)
	}
	if _, err := chooseFrom(t, sourceTree(sourceFilesThatMakeAnApp)...); !errors.Is(err, ErrSourceCode) || errors.Is(err, ErrNoProgram) {
		t.Fatalf("scripts alone: %v", err)
	}
	choice, err := chooseFrom(t, append(sourceTree(sourceFilesThatMakeAnApp-1), helper)...)
	if err != nil || choice.Primary.Path != helper.name {
		t.Fatalf("a few scripts next to a library do not make it a source archive: %+v %v", choice.Primary, err)
	}
	choice, err = chooseFrom(t, append(sourceTree(40), helper, entry{name: "app/bin/tool", body: elfBytes(9000)})...)
	if err != nil || choice.Primary.Path != "app/bin/tool" {
		t.Fatalf("a real program wins however many scripts ship with it: %+v %v", choice.Primary, err)
	}
	choice, err = chooseFrom(t, helper)
	if err != nil || choice.Primary.Path != helper.name {
		t.Fatalf("a library on its own is still analyzed: %+v %v", choice.Primary, err)
	}
	if failureCode(ErrSourceCode) != "source_code" {
		t.Fatal("the worker needs its own code for this")
	}
}
