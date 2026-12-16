//go:build darwin

// best-effort 读取 macOS 本地网络授权状态。
//
// 权威存储是 /Library/Preferences/com.apple.networkextension.plist(world-readable,
// NSKeyedArchiver 二进制 plist)。NEPathRule 形态(2026-12-16 spike 对本机 98 条
// 规则 + 7 轮可控实验钉死):
//
//	允许 = {DenyAll:F, DenyMulticast:F, MulticastPreferenceSet:T}
//	拒绝 = {DenyAll:F, DenyMulticast:T, MulticastPreferenceSet:T}   ← 不是 DenyAll!
//	未决定 = 无规则,或 {MulticastPreferenceSet:F}(默认拦截在生效)
//
// 两个关键事实:
//   - 全库规则的 DesignatedRequirement 恒空——DR 不落盘,匹配只认 Path;
//   - 规则的 Path 是**解析符号链接后的真实路径**(本机实证:Caskroom 版本目录,
//     不是 /opt/homebrew/bin 链接),所以这里必须 EvalSymlinks。
//
// 解码链:plutil(系统自带)把 bplist 转成 XML → encoding/xml 解析成节点树 →
// 取 $objects 数组 → 含 DenyAll 键的 dict 即 NEPathRule,其 Path 字段是
// CF$UID 引用,需回解到 $objects 里的字符串。这是 Apple 私有格式,随系统
// 版本可能变化:任何解析失败一律 StateUnknown,调用方(doctor)不输出该行
// ——本读取只服务诊断展示,永不阻塞任何流程。
package localnet

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// policyPlist 是本地网络授权的权威存储(world-readable,无需 root)。
const policyPlist = "/Library/Preferences/com.apple.networkextension.plist"

// 具名真实实现(测试 Cleanup 恢复用)。
func plutilConvertReal(path string) ([]byte, error) {
	out, err := exec.Command("/usr/bin/plutil", "-convert", "xml1", "-o", "-", path).Output()
	if err != nil {
		return nil, fmt.Errorf("localnet: plutil convert: %w", err)
	}
	return out, nil
}

func selfExePathReal() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// 测试缝。
var (
	plutilConvert = plutilConvertReal
	selfExePath   = selfExePathReal
)

// currentState 判定本进程(按自身真实路径)的本地网络授权状态。
func currentState() State {
	return stateOf(selfPath())
}

// stateOf 判定**指定可执行文件**的授权状态。本地网络授权按真实路径记账,
// 而「谁在打洞」与「谁在跑 doctor」往往不是同一个文件(daemon 跑在状态
// 目录的稳定副本上,doctor 是 PATH 里的命令行)——诊断 daemon 时必须传
// daemon 的稳定路径,否则读到的是 doctor 自己的未决定态,误导排查。
func stateOf(exe string) State {
	if exe == "" {
		return StateUnknown
	}
	return stateForExe(policyPlist, exe)
}

func selfPath() string {
	p, _ := selfExePath()
	return p
}

func stateForExe(plistPath, exe string) State {
	if exe == "" {
		return StateUnknown
	}
	xmlData, err := plutilConvert(plistPath)
	if err != nil {
		return StateUnknown
	}
	rules, err := parsePolicyRules(xmlData)
	if err != nil {
		return StateUnknown
	}
	for _, r := range rules {
		if r.Path != exe {
			continue
		}
		switch {
		case !r.MulticastPreference:
			return StateUndecided // 规则在,用户未决定(默认拦截在生效)
		case r.DenyAll || r.DenyMulticast:
			return StateDenied
		default:
			return StateAllowed
		}
	}
	return StateUndecided
}

// pathRule 是策略库里一条 NEPathRule 摘要(仅诊断所需字段)。
type pathRule struct {
	Path                string
	DenyAll             bool
	DenyMulticast       bool
	MulticastPreference bool // MulticastPreferenceSet:「用户已决定」标记位
}

// parsePolicyRules 从 plutil 转出的 XML 里摘取全部 NEPathRule。
func parsePolicyRules(data []byte) ([]pathRule, error) {
	root, err := parseXMLPlist(data)
	if err != nil {
		return nil, err
	}
	objects := keyedArray(root, "$objects")
	if objects == nil {
		return nil, fmt.Errorf("localnet: $objects array not found")
	}
	var rules []pathRule
	for _, el := range objects {
		d, ok := el.(plistDict)
		if !ok {
			continue
		}
		if _, hasDeny := d["DenyAll"]; !hasDeny {
			continue // 只认 NEPathRule 字段集
		}
		rules = append(rules, pathRule{
			Path:                resolveString(d["Path"], objects),
			DenyAll:             truthy(d["DenyAll"]),
			DenyMulticast:       truthy(d["DenyMulticast"]),
			MulticastPreference: truthy(d["MulticastPreferenceSet"]),
		})
	}
	return rules, nil
}

// ---- 通用 XML plist 节点树 ----

type plistDict map[string]any
type plistArray []any
type plistUID uint64

// parseXMLPlist 把 plutil 转出的 XML plist 解析成 dict/array/标量节点树。
// 外层是 <?xml … ?><!DOCTYPE …><plist><dict>…:跳过到首个元素。
func parseXMLPlist(data []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if t, ok := tok.(xml.StartElement); ok {
			return parseNode(dec, t)
		}
	}
}

func parseNode(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		d := plistDict{}
		var key string
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			t, ok := tok.(xml.StartElement)
			if ok && t.Name.Local == "key" {
				var s string
				if err := dec.DecodeElement(&s, &t); err != nil {
					return nil, err
				}
				key = s
				continue
			}
			if t2, ok2 := tok.(xml.EndElement); ok2 && t2.Name.Local == "dict" {
				// NSKeyedArchiver 的对象引用在 XML 里是单键 CF$UID 的
				// dict——归一化成 UID 节点,供 resolveString 回解
				if n, only := d["CF$UID"]; len(d) == 1 && only {
					if iv, isInt := n.(int64); isInt {
						return plistUID(iv), nil
					}
				}
				return d, nil
			}
			if ok {
				v, err := parseNode(dec, t)
				if err != nil {
					return nil, err
				}
				if key != "" {
					d[key] = v
					key = ""
				}
			}
		}
	case "array":
		a := plistArray{}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if t2, ok2 := tok.(xml.EndElement); ok2 && t2.Name.Local == "array" {
				return a, nil
			}
			if t, ok := tok.(xml.StartElement); ok {
				v, err := parseNode(dec, t)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
		}
	case "string":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		return s, nil
	case "true", "false":
		return start.Name.Local == "true", nil
	case "integer":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, err
		}
		return n, nil
	case "real", "date", "data":
		var skip string
		return skip, dec.DecodeElement(&skip, &start)
	case "plist":
		// 根包装元素:进入其唯一子元素
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if t, ok := tok.(xml.StartElement); ok {
				return parseNode(dec, t)
			}
		}
	default:
		return nil, fmt.Errorf("localnet: unexpected plist element %q", start.Name.Local)
	}
}

// keyedArray 从根 dict 里取键对应的数组。
func keyedArray(root any, key string) plistArray {
	d, ok := root.(plistDict)
	if !ok {
		return nil
	}
	a, _ := d[key].(plistArray)
	return a
}

// resolveString 把 CF$UID 引用回解到 $objects 里的字符串;直接给字符串的
// (非归档形态)原样返回。
func resolveString(v any, objects plistArray) string {
	switch t := v.(type) {
	case string:
		return t
	case plistUID:
		idx := int(t)
		if idx < 0 || idx >= len(objects) {
			return ""
		}
		s, _ := objects[idx].(string)
		return s
	}
	return ""
}

// truthy 把节点值当布尔读(缺省 false)。
func truthy(v any) bool {
	b, _ := v.(bool)
	return b
}
