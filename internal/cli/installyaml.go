package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
	"go.yaml.in/yaml/v3"
)

// mergeHermesConfig 把 devpilot 条目并进 ~/.hermes/config.yaml 的 hooks 块
// (卸载时只删自家条目)。
//
// Hermes 的 hooks schema:hooks.<event> 是条目数组,每条 {matcher?, command,
// timeout, fail_closed}。合并走 yaml.Node 保序保注释(用户 config.yaml 里
// 常有手写注释,整树重编码会丢);只动 hooks 键下的自家条目——按命令串里
// 的 marker 识别。YAML 解析失败拒写(绝不破坏用户配置)。
func mergeHermesConfig(path string, prof agent.Profile, exe string, mode config.ApprovalMode, install bool) (bool, error) {
	// hermes 的事件表不受模式影响,但闸门形态(--gate 旗标 + fail_closed)
	// 跟随模式,签名与其余格式对齐。
	var original []byte
	exists := false
	if data, err := os.ReadFile(path); err == nil {
		original, exists = data, true
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}

	changed, updated, err := hermesHooksNode(original, prof, exe, mode, install)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(updated); err != nil {
		return false, err
	}
	_ = enc.Close()
	data := buf.Bytes()
	if exists && bytes.Equal(bytes.TrimSpace(original), bytes.TrimSpace(data)) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if exists {
		bak := path + ".devpilot.bak"
		if err := os.WriteFile(bak, original, 0o600); err != nil {
			return false, fmt.Errorf("failed to back up %s: %w", path, err)
		}
	}
	if err := config.WriteAtomic(path, data, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// hermesHooksNode 纯逻辑:在原文档节点上增删 hooks 块下的自家条目,返回
// (是否有变化, 应写回的文档节点)。空文件/无 hooks 键按「待建的空文档」起。
func hermesHooksNode(original []byte, prof agent.Profile, exe string, mode config.ApprovalMode, install bool) (bool, *yaml.Node, error) {
	var doc yaml.Node
	if len(bytes.TrimSpace(original)) > 0 {
		if err := yaml.Unmarshal(original, &doc); err != nil {
			return false, nil, fmt.Errorf("%s is not valid YAML; refusing to modify", docPath(prof))
		}
	}
	if doc.Kind == 0 {
		// 空文档:造一个 mapping 根。
		doc.Kind = yaml.DocumentNode
		root := &yaml.Node{Kind: yaml.MappingNode}
		doc.Content = []*yaml.Node{root}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return false, nil, fmt.Errorf("%s: top level is not a mapping; refusing to modify", docPath(prof))
	}

	gate := wantsGate(prof, mode)
	command := commandLine(exe, string(prof.Wire), gate)
	timeout := hookTimeout(prof)
	desired := map[string]bool{}
	for _, ev := range prof.Events {
		desired[ev.Event] = true
	}

	changed := false
	hooks := mappingChild(root, "hooks")
	if hooks == nil {
		hooks = &yaml.Node{Kind: yaml.MappingNode}
		if install {
			setMappingChild(root, "hooks", hooks)
			changed = true
		}
	}
	if hooks.Kind != yaml.MappingNode {
		return false, nil, fmt.Errorf("%s: hooks is not a mapping; refusing to modify", docPath(prof))
	}

	// 逐事件:先删自家旧条目(按 marker),install 时再追加新条目。
	for _, ev := range prof.Events {
		seq := mappingChild(hooks, ev.Event)
		kept := []*yaml.Node{}
		if seq != nil {
			if seq.Kind != yaml.SequenceNode {
				return false, nil, fmt.Errorf("%s: hooks.%s is not a list; refusing to modify", docPath(prof), ev.Event)
			}
			for _, item := range seq.Content {
				if !isHermesOurEntry(item, string(prof.Wire)) {
					kept = append(kept, item)
				} else {
					changed = true
				}
			}
		}
		if install && desired[ev.Event] {
			kept = append(kept, hermesEntryNode(command, timeout, gate))
			changed = true
		}
		switch {
		case len(kept) == 0:
			if seq != nil {
				removeMappingChild(hooks, ev.Event)
			}
		default:
			node := &yaml.Node{Kind: yaml.SequenceNode}
			node.Content = kept
			setMappingChild(hooks, ev.Event, node)
		}
	}
	// hooks 块空了就整键摘掉(卸载场景),不留空壳。
	if len(hooks.Content) == 0 {
		if removeMappingChild(root, "hooks") {
			changed = true
		}
	}
	return changed, &doc, nil
}

// hermesEntryNode 造一条 {command, timeout[, fail_closed]} 条目节点。数值
// 用 !!int 标量(timeout 是 hermes 按 int 读的字段,写成带引号字符串有
// 被 clamp 逻辑拒绝的风险);闸门安装形态带 fail_closed: true——hook 进程
// 超时/崩溃时 hermes 侧直接 block,与 daemon 单侧 fail-closed 互为保险。
func hermesEntryNode(command string, timeout int, gate bool) *yaml.Node {
	entry := &yaml.Node{Kind: yaml.MappingNode}
	appendKV := func(k, v, tag string) {
		entry.Content = append(entry.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: k},
			&yaml.Node{Kind: yaml.ScalarNode, Value: v, Tag: tag})
	}
	appendKV("command", command, "!!str")
	appendKV("timeout", fmt.Sprintf("%d", timeout), "!!int")
	if gate {
		appendKV("fail_closed", "true", "!!bool")
	}
	return entry
}

// isHermesOurEntry 判一条 YAML 映射是否我们的:command 标量含任一自家
// marker(普通安装 / --gate 闸门安装,同 entryMarkers 纪律)。
func isHermesOurEntry(item *yaml.Node, agentName string) bool {
	if item == nil || item.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(item.Content); i += 2 {
		k, v := item.Content[i], item.Content[i+1]
		if k.Value == "command" && v.Kind == yaml.ScalarNode {
			// 路径带空格时命令带引号,marker 整串被引号切断——归一化后再认
			// (与 install.go 的 normalizeMarkerText 同因同法)。
			normalized := normalizeMarkerText([]byte(v.Value))
			for _, m := range entryMarkers(agentName) {
				if bytes.Contains(normalized, []byte(m)) {
					return true
				}
			}
		}
	}
	return false
}

// mappingChild 取映射节点里 key 的值节点(缺返回 nil)。
func mappingChild(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// setMappingChild 插入或替换映射里 key 的值节点(键节点保留原注释)。
func setMappingChild(mapping *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content[i+1] = value
			return
		}
	}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
}

// removeMappingChild 删映射里 key 的键值对;返回是否删了。
func removeMappingChild(mapping *yaml.Node, key string) bool {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return true
		}
	}
	return false
}

// docPath 是错误信息里的档案文件名(与 mergeHermesConfig 的输入一致)。
func docPath(prof agent.Profile) string {
	if prof.HookFile == nil {
		return "config.yaml"
	}
	p, err := prof.HookFile.Path()
	if err != nil {
		return "config.yaml"
	}
	return p
}
