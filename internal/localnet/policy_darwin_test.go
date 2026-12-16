//go:build darwin

package localnet

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

// fixture 按本机真实策略库(plutil -convert xml1 实拍)的形态构造 XML:
// NSKeyedArchiver 顶层 dict + $objects 数组;字符串字面量在数组里,规则的
// Path/SigningIdentifier 通过 CF$UID 引用它们;规则 dict 内嵌 CF$UID 包装。
func fixture(objectsXML string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>$archiver</key>
	<string>NSKeyedArchiver</string>
	<key>$objects</key>
	<array>` + objectsXML + `</array>
	<key>$top</key>
	<dict>
		<key>root</key>
		<dict>
			<key>CF$UID</key>
			<integer>1</integer>
		</dict>
	</dict>
</dict>
</plist>`)
}

// ruleXML 是本机实拍的 NEPathRule 字段集(字段序与 plutil 输出一致)。
func ruleXML(denyAll, denyMulticast, mps bool, pathUID int) string {
	b := func(v bool) string {
		if v {
			return "true"
		}
		return "false"
	}
	return `<dict>
			<key>$class</key>
			<dict><key>CF$UID</key><integer>199</integer></dict>
			<key>AllowEmptyDesignatedRequirement</key>
			<true/>
			<key>CellularBehavior</key>
			<integer>0</integer>
			<key>DenyAll</key>
			<` + b(denyAll) + `/>
			<key>DenyMulticast</key>
			<` + b(denyMulticast) + `/>
			<key>DesignatedRequirement</key>
			<dict><key>CF$UID</key><integer>0</integer></dict>
			<key>MulticastPreferenceSet</key>
			<` + b(mps) + `/>
			<key>Path</key>
			<dict><key>CF$UID</key><integer>` + strconv.Itoa(pathUID) + `</integer></dict>
			<key>SigningIdentifier</key>
			<dict><key>CF$UID</key><integer>97</integer></dict>
			<key>WiFiBehavior</key>
			<integer>0</integer>
		</dict>`
}

const (
	hookAPath = "/opt/homebrew/Caskroom/devpilot-hook/0.14.0/devpilot-hook"
	hookBPath = "/private/tmp/lnp-spike/b6/probe"
	hookCPath = "/usr/local/bin/tool"
)

// fixtureObjects 模拟本机真实库的四种形态:
//
//	0  $null
//	1  hook A 路径
//	2  规则 A allow(spike A 轮实拍)
//	3  hook B 路径
//	4  规则 B deny(spike B6 实拍:DenyMulticast=T + MPS=T,DenyAll=F)
//	5  规则 C 未决定(MPS=F,本机 68 条系统条目形态),Path→$null
//	6  hook C 路径
//	7  规则 C 未决定,Path→6
//	8  "a.out"
//	99 越界(引用错误形态)
var fixtureObjects = strings.Join([]string{
	`<string>$null</string>`,
	`<string>` + hookAPath + `</string>`,
	ruleXML(false, false, true, 1),
	`<string>` + hookBPath + `</string>`,
	ruleXML(false, true, true, 3),
	ruleXML(false, true, false, 0), // Path→$null(0)
	`<string>` + hookCPath + `</string>`,
	ruleXML(false, true, false, 6),
	`<string>a.out</string>`,
}, "\n")

func stubExe(t *testing.T, path string) {
	t.Helper()
	old := selfExePath
	selfExePath = func() (string, error) { return path, nil }
	t.Cleanup(func() { selfExePath = old })
}

func stubPolicy(t *testing.T, data []byte, err error) {
	t.Helper()
	old := plutilConvert
	plutilConvert = func(string) ([]byte, error) { return data, err }
	t.Cleanup(func() { plutilConvert = old })
}

func TestParsePolicyRulesResolvesUIDPath(t *testing.T) {
	rules, err := parsePolicyRules(fixture(fixtureObjects))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(rules) != 4 {
		t.Fatalf("rules = %d, want 4:\n%+v", len(rules), rules)
	}
	byPath := map[string]pathRule{}
	for _, r := range rules {
		byPath[r.Path] = r
	}
	// UID 必须回解成字符串
	a, ok := byPath[hookAPath]
	if !ok {
		t.Fatalf("hook A 规则丢失: %+v", rules)
	}
	if a.DenyAll || a.DenyMulticast || !a.MulticastPreference {
		t.Fatalf("hook A 应为 allow 形态: %+v", a)
	}
	b := byPath[hookBPath]
	if b.DenyAll || !b.DenyMulticast || !b.MulticastPreference {
		t.Fatalf("hook B 应为 deny 形态(B6 实拍): %+v", b)
	}
	c := byPath[hookCPath]
	if c.MulticastPreference {
		t.Fatalf("hook C 应为未决定形态: %+v", c)
	}
	// Path→$null(UID 0→"$null" 字符串)的规则被原样保留,但不会匹配任何路径
	if _, ok := byPath["$null"]; !ok {
		t.Fatalf("path=$null 规则应保留: %+v", rules)
	}
}

func TestStateForExeAllShapes(t *testing.T) {
	stubPolicy(t, fixture(fixtureObjects), nil)

	cases := []struct {
		exe  string
		want State
	}{
		{hookAPath, StateAllowed}, // allow 形态
		{hookBPath, StateDenied},  // deny 形态(B6 实拍)
		{hookCPath, StateUndecided},
		{"/Applications/Unlisted.app/MacOS/Unlisted", StateUndecided}, // 无规则
	}
	for _, c := range cases {
		if got := stateForExe("fake.plist", c.exe); got != c.want {
			t.Fatalf("exe=%s state = %s, want %s", c.exe, got, c.want)
		}
	}
}

func TestStateForExeUnreadable(t *testing.T) {
	stubPolicy(t, nil, errors.New("boom"))
	if got := stateForExe("nope.plist", "/x/y"); got != StateUnknown {
		t.Fatalf("state = %s, want unknown", got)
	}
}

func TestStateForExeGarbageXML(t *testing.T) {
	stubPolicy(t, []byte("<this-is-not-a-plist"), nil)
	if got := stateForExe("weird.plist", "/x/y"); got != StateUnknown {
		t.Fatalf("state = %s, want unknown", got)
	}
}

func TestStateForExeNoObjectsArray(t *testing.T) {
	stubPolicy(t, []byte(`<?xml version="1.0"?><plist version="1.0"><dict><key>other</key><string>x</string></dict></plist>`), nil)
	if got := stateForExe("weird.plist", "/x/y"); got != StateUnknown {
		t.Fatalf("state = %s, want unknown", got)
	}
}

func TestStateOfEmptyExe(t *testing.T) {
	if got := stateOf(""); got != StateUnknown {
		t.Fatalf("state = %s, want unknown", got)
	}
}
