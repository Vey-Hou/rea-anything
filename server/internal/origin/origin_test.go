package origin

import (
	"strings"
	"testing"
)

func TestNormalizeFollowsTheDocumentedExamples(t *testing.T) {
	cases := []struct {
		source string
		want   Origin
	}{
		{"org.woheller69.level.Level#onCreate", Origin{KindClass, "org.woheller69.level.Level"}},
		{"org.woheller69.level.orientation.OrientationProvider.onSensorChanged(SensorEvent)", Origin{KindClass, "org.woheller69.level.orientation.OrientationProvider"}},
		{"org.woheller69.level.Level 字段", Origin{KindClass, "org.woheller69.level.Level"}},
		{"cicada.Providers.<clinit>", Origin{KindClass, "cicada.Providers"}},
		{"cicada.UpdateChecker.FEED", Origin{KindClass, "cicada.UpdateChecker"}},
		{"AndroidManifest.xml activity com.wquguru.cicada.MainActivity", Origin{KindFile, "AndroidManifest.xml"}},
		{"AndroidManifest.xml / org.woheller69.level.*", Origin{KindFile, "AndroidManifest.xml"}},
		{"org.woheller69.level 包类清单", Origin{KindOther, OtherKey}},
		{"main.js:5:14-5:188", Origin{KindFile, "main.js"}},
		{"main.js:11 / src/sync.js:7", Origin{KindFile, "main.js"}},
		{"src/sync.js:7 property read /publicSite", Origin{KindFile, "src/sync.js"}},
		{"package.json", Origin{KindFile, "package.json"}},
		{"META-INF/MANIFEST.MF", Origin{KindFile, "META-INF/MANIFEST.MF"}},
		{"Payload/iSH.app/Info.plist", Origin{KindFile, "Payload/iSH.app/Info.plist"}},
		{"control/control", Origin{KindFile, "control/control"}},
		{"/tmp/prepared/sample (ELF header, offset 1391408)", Origin{KindFile, MainProgramKey}},
		{"/tmp/prepared/app/src/sync.js:7", Origin{KindFile, "src/sync.js"}},
		{"/tmp/prepared/app/package.json", Origin{KindFile, "package.json"}},
		{"/tmp/prepared/app/../../etc/passwd", Origin{KindOther, OtherKey}},
		{"AppDelegate::boot 0x10001f43c", Origin{KindClass, "AppDelegate"}},
		{"inspect_binary_hardening rows[2] (relro)", Origin{KindCheck, "inspect_binary_hardening"}},
		{"inspect_binary_hardening: stack_protector 行", Origin{KindCheck, "inspect_binary_hardening"}},
		{"search_strings 'http' @ 0x14008a048", Origin{KindCheck, "search_strings"}},
		{`trace_feature("main") -> match @0x100061cc4`, Origin{KindCheck, "trace_feature"}},
		{"binary_overview", Origin{KindCheck, "binary_overview"}},
		{"user_strings 0x70002a75", Origin{KindCheck, "user_strings"}},
		{"procedure_pseudo_code 0x14001DBC0", Origin{KindFunction, "0x14001dbc0"}},
		{"procedure_pseudo_code 'entry'", Origin{KindCheck, "procedure_pseudo_code"}},
		{"procedure_callers SetConsoleMode → 0x1400020e0", Origin{KindFunction, "0x1400020e0"}},
		{"FUN_140001670 pseudocode / 0x14008a098 帮助串", Origin{KindFunction, "FUN_140001670"}},
		{"call_edges Paket.Bootstrapper.PaketRunner.Run @il 16-70", Origin{KindClass, "Paket.Bootstrapper.PaketRunner.Run"}},
		{"Paket.Bootstrapper.PaketHashFile", Origin{KindClass, "Paket.Bootstrapper.PaketHashFile"}},
		{"universal header: arm64", Origin{KindOther, OtherKey}},
		{"类清单", Origin{KindOther, OtherKey}},
		{"jadx class inventory", Origin{KindOther, OtherKey}},
	}
	for _, c := range cases {
		if got := Normalize(c.source); got != c.want {
			t.Errorf("Normalize(%q) = %+v, want %+v", c.source, got, c.want)
		}
	}
}

func TestNormalizeNeverFailsOnHostileOrEmptyText(t *testing.T) {
	sources := []string{
		"", "   ", "/", "//", "../../etc/passwd", "a.b", "A", "0x", ";;;", " / ", "$(rm -rf /)", "`id`",
		strings.Repeat("a.", 5000) + "B", strings.Repeat("/", 5000), "\x00\x01", "名字.类#方法", "http://example.com/a/b.js:1",
	}
	kinds := map[string]bool{KindClass: true, KindFile: true, KindFunction: true, KindCheck: true, KindOther: true}
	for _, source := range sources {
		got := Normalize(source)
		if !kinds[got.Kind] || got.Key == "" {
			t.Errorf("Normalize(%q) = %+v", source, got)
		}
		if strings.HasPrefix(got.Key, "/tmp/") {
			t.Errorf("Normalize(%q) leaks a sandbox path: %q", source, got.Key)
		}
	}
	if got := Normalize("../../etc/passwd"); got.Kind != KindOther {
		t.Errorf("a path that climbs out is not a location: %+v", got)
	}
}
