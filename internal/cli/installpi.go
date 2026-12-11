package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// Pi 扩展安装器:pi 没有 hooks 配置体系,接入靠全局扩展文件
// ~/.pi/agent/extensions/devpilot-hook.ts(jiti 直载 TS)。结构与 opencode
// 插件同款:扩展只做「组装 JSON → spawn devpilot-hook → 读 stdout 决策」,
// 配置解析/token/网关寻址全在 CLI 侧,换端口换 token 不用重装。

// piExtensionVersion 是扩展文件协议版本;升级插件内容时递增。
const piExtensionVersion = 1

// piExtensionMarker 是扩展文件的身份标记(首行注释),卸载只删带标记的
// 文件,绝不碰用户自己的扩展。
const piExtensionMarker = "devpilot-hook managed extension"

// piExtensionName 是扩展文件名(固定 .ts,pi 的扩展目录扫 *.ts/*.js)。
const piExtensionName = "devpilot-hook.ts"

// piExtensionPath 返回全局扩展文件路径(pi 官方布局 ~/.pi/agent/extensions)。
// PI_HOME?pi 官方无家目录环境变量文档化,固定 ~/.pi。
func piExtensionPath() (string, error) {
	return homeFile(".pi", "agent", "extensions", piExtensionName)
}

// piGate 决定扩展的无决策兜向:闸门模式(pre-tool-use)block,默认模式放行。
// 安装命令的 --gate 旗标由 commandLine 写进 EXE 命令,扩展按它区分。
func installPiExtension(exe string, mode config.ApprovalMode) (bool, error) {
	prof, ok := agent.Lookup("pi")
	if !ok {
		return false, fmt.Errorf("unknown agent: pi")
	}
	path, err := piExtensionPath()
	if err != nil {
		return false, err
	}
	source := piExtensionSource(prof.HookCommand(exe, wantsGate(prof, mode)))
	if original, readErr := os.ReadFile(path); readErr == nil {
		if !isManagedPiExtension(original) {
			return false, fmt.Errorf("%s exists and is not a devpilot-hook managed extension; refusing to overwrite", path)
		}
		if strings.TrimSpace(string(original)) == strings.TrimSpace(source) {
			return false, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if err := config.WriteAtomic(path, []byte(source), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// uninstallPiExtension 删除自家扩展文件;不带标记的用户文件原样保留。
func uninstallPiExtension() (bool, error) {
	path, err := piExtensionPath()
	if err != nil {
		return false, err
	}
	original, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if !isManagedPiExtension(original) {
		return false, nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to remove %s: %w", path, err)
	}
	return true, nil
}

// isManagedPiExtension 判断文件内容是否出自 devpilot-hook。
func isManagedPiExtension(data []byte) bool {
	return bytes.Contains(data, []byte(piExtensionMarker))
}

// piExtensionSource 生成扩展源码;hookCommand 是安装命令(含 --gate 形态
// 由调用方决定),EXE 路径与兜底文案恒以 JS 字符串字面量注入。
func piExtensionSource(hookCommand string) string {
	quotedExe, err := json.Marshal(hookCommand)
	if err != nil {
		quotedExe = []byte(`"devpilot-hook hook pi"`)
	}
	quotedDeny, err := json.Marshal(agent.DenyFallbackMessage)
	if err != nil {
		quotedDeny = []byte(`"Denied from phone"`)
	}
	return fmt.Sprintf(`// %s v%d — do not edit.
// Reinstall: devpilot-hook install --agent pi
// Remove:    devpilot-hook uninstall --agent pi
const EXE = %s;
const DENY_FALLBACK = %s;
// 遥测事件(会话边界/回合结束)的兜底超时:CLI 本地失败是毫秒级,该上限
// 只兜 EXE 卡死,不给工具链加可感知延迟。审批等待窗由 CLI 侧按配置派生
// (+50s),扩展再套一层保险丝(+120s),读不到配置回落 1800s 基线。
const TELEMETRY_TIMEOUT_MS = 15000;
const DEFAULT_APPROVAL_SECONDS = 1800;

import { spawn } from "node:child_process";
import { readFile } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";

// configRoot 复刻 Go os.UserConfigDir:macOS 走 ~/Library/Application
// Support,其余平台 XDG_CONFIG_HOME 或 ~/.config(与 opencode 插件同款)。
function configRoot() {
  if (process.platform === "darwin") return join(homedir(), "Library", "Application Support");
  return process.env.XDG_CONFIG_HOME || join(homedir(), ".config");
}

// 闸门形态由安装命令携带(--gate):EXE 命令含 --gate = pre-tool-use 模式,
// 无决策/失败一律 block(pi 无原生弹窗,fail-open 等于无闸执行);默认模式
// 不改 pi 原生行为,无决策即放行(只有通知卡)。
const GATE = EXE.includes("--gate");

// daemon 状态目录里的审批窗(秒):读不到回落默认。保险丝 = 审批窗 + 120s。
let approvalFuseMs = null;
async function approvalTimeoutMs() {
  if (approvalFuseMs !== null) return approvalFuseMs;
  let seconds = DEFAULT_APPROVAL_SECONDS;
  try {
    const cfg = JSON.parse(await readFile(join(configRoot(), "devpilot-hook", "config.json"), "utf8"));
    if (Number(cfg && cfg.approval_timeout_seconds) > 0) seconds = Number(cfg.approval_timeout_seconds);
  } catch {}
  approvalFuseMs = (seconds + 120) * 1000;
  return approvalFuseMs;
}

// callHook 起 EXE 子进程喂 JSON,收 stdout 上的决策;任何失败一律
// resolve(null)——兜向由 GATE 决定,扩展绝不向 pi 抛错(官方 fail-safe:
// handler 抛错 = block,这里显式接管)。
function callHook(payload, timeoutMs) {
  return new Promise((resolve) => {
    let child;
    try {
      child = spawn(EXE, { stdio: ["pipe", "pipe", "ignore"], shell: true });
    } catch {
      resolve(null);
      return;
    }
    let out = "";
    let done = false;
    const finish = (value) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      try { child.kill(); } catch {}
      resolve(value);
    };
    const timer = setTimeout(() => finish(null), timeoutMs);
    child.stdout.on("data", (chunk) => { out += chunk; });
    child.on("error", () => finish(null));
    child.on("close", () => {
      const text = out.trim();
      if (!text) { finish(null); return; }
      try { finish(JSON.parse(text)); } catch { finish(null); }
    });
    try { child.stdin.end(JSON.stringify(payload)); } catch { finish(null); }
  });
}

// approveOrBlock 按 GATE 套无决策兜向;返回 undefined = 放行(pi 约定)。
async function approveOrBlock(payload) {
  const decision = await callHook(payload, await approvalTimeoutMs());
  if (decision && decision.decision === "allow") return undefined;
  if (decision && decision.decision === "deny") {
    return { block: true, reason: decision.message || DENY_FALLBACK };
  }
  if (GATE) return { block: true, reason: DENY_FALLBACK };
  return undefined;
}

export default function (pi) {
  // 会话边界:session_start(reason=…) / session_shutdown(reason=…)。
  pi.on("session_start", async (event, ctx) => {
    try {
      await callHook({
        hook_event_name: "SessionStart",
        session_id: ctx.sessionManager.getSessionId() || "",
        cwd: ctx.cwd || "",
      }, TELEMETRY_TIMEOUT_MS);
    } catch {}
  });
  pi.on("session_shutdown", async (event, ctx) => {
    try {
      await callHook({
        hook_event_name: "SessionEnd",
        session_id: ctx.sessionManager.getSessionId() || "",
        cwd: ctx.cwd || "",
      }, TELEMETRY_TIMEOUT_MS);
    } catch {}
  });

  // 审批点/遥测点:tool_call 在执行前 await(官方 agent-loop 纪律),
  // 返回 {block:true,reason} 拒、undefined 放。
  pi.on("tool_call", async (event, ctx) => {
    try {
      return await approveOrBlock({
        hook_event_name: "PreToolUse",
        session_id: ctx.sessionManager.getSessionId() || "",
        cwd: ctx.cwd || "",
        tool_name: event.toolName || "",
        tool_use_id: event.toolCallId || "",
        tool_input: event.input || {},
      });
    } catch (e) {
      if (GATE) return { block: true, reason: DENY_FALLBACK };
      return undefined;
    }
  });

  // 工具完成遥测;读不到输入不阻断链路。
  pi.on("tool_execution_end", async (event, ctx) => {
    try {
      await callHook({
        hook_event_name: "PostToolUse",
        session_id: ctx.sessionManager.getSessionId() || "",
        cwd: ctx.cwd || "",
        tool_name: (event && event.toolName) || "",
        tool_use_id: (event && event.toolCallId) || "",
      }, TELEMETRY_TIMEOUT_MS);
    } catch {}
  });

  // 回合结束:event.message 是本轮 Message 对象(1.0.106 实弹实证:含
  // role/content/usage/stopReason,不是字符串)——摘 text 部件拼串喂
  // last_assistant_message;字符串形态兼容(防上游改回)。
  pi.on("turn_end", async (event, ctx) => {
    try {
      const m = (event && event.message) || null;
      let text = "";
      if (typeof m === "string") {
        text = m;
      } else if (m && Array.isArray(m.content)) {
        text = m.content
          .map((part) => (part && part.type === "text" && typeof part.text === "string" ? part.text : ""))
          .filter(Boolean)
          .join("\n");
      }
      await callHook({
        hook_event_name: "Stop",
        session_id: ctx.sessionManager.getSessionId() || "",
        cwd: ctx.cwd || "",
        last_assistant_message: text,
      }, TELEMETRY_TIMEOUT_MS);
    } catch {}
  });
}
`, piExtensionMarker, piExtensionVersion, string(quotedExe), string(quotedDeny))
}
