#!/bin/sh
# darwin 产物 Developer ID 签名(GoReleaser builds hooks.post 逐产物调用)。
#
# 用途与边界(2026-12-16 spike 结论):
#   - 签名**不承担**本地网络授权的止弹(授权按真实路径记账,稳定副本机制
#     才是根修,见 internal/cli/daemoncopy.go);签名是卫生工程:防火墙署名
#     不再显示 a.out、对齐 TN3179「用 Apple 签发身份跟踪身份」的构建期建议。
#   - 非 Mach-O 输入(万一路径传错)直接放行;APPLE_DEVID_IDENTITY 未设置
#     (本地 snapshot 构建)打印 skip 退出 0。
#   - CI 里该脚本必须失败即红(GoReleaser 先 build 后 publish,签名失败不会
#     留下半成品 release)。身份可写证书全名或 SHA-1 哈希——本机两张同名
#     证书(专用 + 另一 app 复用)并存时必须用哈希区分。
#   - 不加 --options runtime:不做公证,cask 装法本就 xattr 去 quarantine。
#   - --identifier com.twotwoba.devpilot-hook 与 LaunchAgent label 一致,
#     一旦发布即近乎永久(授权/防火墙按它记账),日后更改=全体用户重弹。
set -e

target="$1"
if [ -z "$target" ]; then
	echo "usage: codesign-darwin.sh <binary-path>" >&2
	exit 2
fi
# Mach-O 魔数校验:MH_MAGIC_64(0xfeedfacf,盘上小端 = cf fa ed fe)开头才
# 签;Linux 产物直接放行。
magic=$(head -c 4 "$target" | od -An -tx1 | tr -d ' \n')
if [ "$magic" != "cffaedfe" ]; then
	exit 0
fi

identity="${APPLE_DEVID_IDENTITY:-}"
if [ -z "$identity" ]; then
	echo "codesign: APPLE_DEVID_IDENTITY not set, skipping (unsigned snapshot build)" >&2
	exit 0
fi

codesign --force --timestamp --identifier com.twotwoba.devpilot-hook \
	--sign "$identity" "$target"
codesign --verify --strict "$target"
