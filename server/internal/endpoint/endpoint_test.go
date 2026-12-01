package endpoint

import (
	"reflect"
	"strconv"
	"testing"
)

func hosts(text string) []string {
	var out []string
	found, _ := extract(text)
	for _, found := range found {
		out = append(out, found.host)
	}
	return out
}

func TestAddressesAreFound(t *testing.T) {
	cases := map[string][]string{
		"https url with path":     {"LING base https://api.ant-ling.com/v1/ site https://chat.ant-ling.com/platform/api", "api.ant-ling.com", "chat.ant-ling.com"},
		"query string":            {"FEED = https://api.github.com/repos/wquguru/cicada/releases?per_page=20", "api.github.com"},
		"bare host in prose":      {"POST 到 cicada.indaloop.app。也走 deepseek.ai/api/v1/，", "cicada.indaloop.app", "deepseek.ai"},
		"plain http":              {`0x1000b5696 "http://captive.apple.com"（25 字节）`, "captive.apple.com"},
		"private ipv4 with port":  {"connects to 10.20.30.40:8443 on start", "10.20.30.40"},
		"public ipv4":             {"falls back to DNS 8.8.8.8 and 1.1.1.1.", "8.8.8.8", "1.1.1.1"},
		"ipv4 in url":             {"http://192.168.1.10/admin", "192.168.1.10"},
		"bracketed ipv6":          {"wss://[2001:db8::1]:443/ws", "2001:db8::1"},
		"bare ipv6":               {"peer fd12:3456:789a::1 reachable", "fd12:3456:789a::1"},
		"localhost url":           {"dev endpoint http://localhost:3000/api", "localhost"},
		"internal host":           {"calls https://billing.prod.internal:8080/pay", "billing.prod.internal"},
		"bare internal with port": {"nas.lan:5000", "nas.lan"},
		"credentials redacted":    {"https://[redacted:url-credentials]@api.example.org.cn/v1", "api.example.org.cn"},
		"mqtt":                    {"broker mqtts://iot.vendor.cn:8883", "iot.vendor.cn"},
	}
	for name, tc := range cases {
		if got := hosts(tc[0]); !reflect.DeepEqual(got, tc[1:]) {
			t.Errorf("%s: got %q, want %q", name, got, tc[1:])
		}
	}
}

func TestOrdinaryTextHasNoAddresses(t *testing.T) {
	inputs := []string{
		"Package org.woheller69.level 3.5 (versionCode 35)",
		"com.wquguru.cicada.CicadaApp.onCreate calls android.app.Activity",
		"uses java.net.HttpURLConnection and System.Net.Http; see okhttp3.internal",
		"cicada.Providers.<clinit> and cicada.UrlTransport.send",
		"reads config.json, Info.plist, libfoo.so, build.sh, README.md and main.py",
		"AppDelegate::configureDns 0x10001fa94 writes /etc/resolv.conf",
		"version 1.0.0.1 of the library; build 10.0.19041.1; OID 1.2.840.113549.1.1.11",
		"netmask 255.255.255.0 and time 12:30:45; network 10.0.0.0/8",
		"AssemblyRef mscorlib/System.Core，均为 4.0.0.0",
		"reads os.name and user.name system properties",
		"deep link myapp://open/settings and file:///etc/hosts and content://media/external",
		"placeholder https://example.com/x and http://foo.test/ and https://${host}/v1",
		"contact dev@company.com for access",
		"Notepad.app/Contents/MacOS and com.example.app",
		"http://[redacted:private-address]/v1",
		"kotlinx.coroutines.internal.ThreadContext and javax.net.ssl",
		"std::vector<int> a::b",
	}
	for _, input := range inputs {
		if got := hosts(input); len(got) != 0 {
			t.Errorf("%q gave %q", input, got)
		}
	}
}

func TestCollectMergesAndRanks(t *testing.T) {
	sources := []Source{
		{Finding: 3, Confidence: "inferred", Texts: []string{"string https://api.vendor.com/v1", "also http://10.0.0.5:8080/debug"}},
		{Finding: 1, Confidence: "observed", Texts: []string{"POST https://api.vendor.com:8443/upload", "api.vendor.com"}},
		{Finding: 2, Confidence: "speculative", Texts: []string{"maybe telemetry.vendor.com"}},
		{Finding: 4, Confidence: "observed", Texts: []string{"UrlTransport.send"}},
	}
	want := []Endpoint{
		{Host: "api.vendor.com", Kind: KindDomain, Schemes: []string{"https"}, Ports: []int{8443}, Confidence: "observed", Findings: []int{1, 3}},
		{Host: "telemetry.vendor.com", Kind: KindDomain, Confidence: "speculative", Findings: []int{2}},
		{Host: "10.0.0.5", Kind: KindIP, Private: true, Schemes: []string{"http"}, Ports: []int{8080}, Confidence: "inferred", Findings: []int{3}},
	}
	if got := Collect(sources); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestCollectIsBounded(t *testing.T) {
	var texts []string
	for i := range MaxEndpoints + 50 {
		texts = append(texts, "https://h"+string(rune('a'+i%26))+strconv.Itoa(i)+".vendor.com/")
	}
	if got := Collect([]Source{{Finding: 1, Confidence: "observed", Texts: texts}}); len(got) != MaxEndpoints {
		t.Fatalf("got %d endpoints", len(got))
	}
}

func TestPackageNamesAreNotDomainsEvenOnARealTopLevelDomain(t *testing.T) {
	sources := []Source{
		{Finding: 1, Confidence: confidenceObserved, Texts: []string{`<queries> 中声明 <package android:name="im.vector.app"/>，用于从旧版 Element Classic 迁移`}},
		{Finding: 2, Confidence: confidenceObserved, Texts: []string{"同时通过 queries 查询旧版 im.vector.app 以支持迁移", "包名：my.notes.app，连接 sync.notes.app:443"}},
		{Finding: 3, Confidence: confidenceInferred, Texts: []string{"深链 https://matrix.to/#/x 与 element.io"}},
	}
	var got []string
	for _, item := range Collect(sources) {
		got = append(got, item.Host)
	}
	want := []string{"sync.notes.app", "element.io", "matrix.to"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("a name declared as a package is dropped wherever it appears; other hosts stay: %v", got)
	}
	linked := Collect([]Source{
		{Finding: 1, Confidence: confidenceObserved, Texts: []string{`package="im.vector.app"`, "https://im.vector.app/login"}},
	})
	if len(linked) != 1 || linked[0].Host != "im.vector.app" || !reflect.DeepEqual(linked[0].Schemes, []string{"https"}) {
		t.Fatalf("a package name that is also used in a URL is still a host: %+v", linked)
	}
}
