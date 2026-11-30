#!/usr/bin/env bash
# SkyCast 开发环境初始化脚本。
#
# 安装并校验：
#   - Go         >= 1.24（构建边缘节点 / 源站 / HTTP DNS）
#   - ffmpeg     （源站多码率转码必需，含 ffprobe）
#   - CoreDNS    （可选，验证 GeoDNS 配置）
#
# 特点：幂等（已满足则跳过）、不修改 shell 配置文件、不改动已存在的安装。
#
# 用法：
#   ./scripts/bootstrap.sh              # 安装全部依赖（含 CoreDNS）
#   ./scripts/bootstrap.sh --no-coredns # 跳过 CoreDNS
#   ./scripts/bootstrap.sh --check      # 只检查，不安装
#   ./scripts/bootstrap.sh --build      # 安装后执行 build + test
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
GO_MIN_MAJOR=1
GO_MIN_MINOR=24

CHECK_ONLY=0
DO_BUILD=0
WITH_COREDNS=1

for arg in "$@"; do
	case "$arg" in
	--check) CHECK_ONLY=1 ;;
	--build) DO_BUILD=1 ;;
	--no-coredns) WITH_COREDNS=0 ;;
	--coredns) WITH_COREDNS=1 ;;
	-h | --help)
		sed -n '2,20p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		printf '未知参数: %s（试试 --help）\n' "$arg" >&2
		exit 2
		;;
	esac
done

ok() { printf '  \033[32m✓\033[0m %s\n' "$*"; }
warn() { printf '  \033[33m!\033[0m %s\n' "$*"; }
die() {
	printf '\033[31m错误: %s\033[0m\n' "$*" >&2
	exit 1
}
section() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
have() { command -v "$1" >/dev/null 2>&1; }

OS="$(uname -s)"
ARCH="$(uname -m)"

# ------------------------------------------------------------------ 版本比较

go_installed_version() {
	have go || {
		echo ""
		return
	}
	go env GOVERSION 2>/dev/null | sed 's/^go//'
}

version_ge() { # version_ge <a.b> <c.d>
	local a_major a_minor b_major b_minor
	a_major="${1%%.*}"
	a_minor="${1#*.}"
	a_minor="${a_minor%%.*}"
	b_major="${2%%.*}"
	b_minor="${2#*.}"
	b_minor="${b_minor%%.*}"
	[[ -z "$a_major" ]] && return 1
	((a_major > b_major)) && return 0
	((a_major < b_major)) && return 1
	((a_minor >= b_minor))
}

# ------------------------------------------------------------------ 安装器

install_with_brew() { # install_with_brew <formula...>
	have brew || return 1
	brew list --formula "$@" >/dev/null 2>&1 && return 0
	printf '  brew install %s ...\n' "$*"
	HOMEBREW_NO_AUTO_UPDATE=1 brew install "$@"
}

linux_pkg_manager() {
	if have apt-get; then
		echo "apt-get"
	elif have dnf; then
		echo "dnf"
	elif have yum; then
		echo "yum"
	else
		echo ""
	fi
}

install_linux_pkg() { # install_linux_pkg <pkg...>
	local pm
	pm="$(linux_pkg_manager)"
	[[ -z "$pm" ]] && return 1
	case "$pm" in
	apt-get)
		sudo apt-get update -qq
		sudo apt-get install -y -qq "$@"
		;;
	dnf) sudo dnf install -y -q "$@" ;;
	yum) sudo yum install -y -q "$@" ;;
	esac
}

# ------------------------------------------------------------------ Go

ensure_go() {
	section "Go (>= ${GO_MIN_MAJOR}.${GO_MIN_MINOR})"
	local ver
	ver="$(go_installed_version)"
	if [[ -n "$ver" ]] && version_ge "$ver" "${GO_MIN_MAJOR}.${GO_MIN_MINOR}"; then
		ok "已安装 go $ver"
		return 0
	fi

	if [[ -n "$ver" ]]; then
		warn "当前 go $ver 低于 ${GO_MIN_MAJOR}.${GO_MIN_MINOR}，尝试升级"
	else
		warn "未检测到 go"
	fi
	[[ "$CHECK_ONLY" == "1" ]] && die "Go 版本不满足要求，请重跑本脚本（去掉 --check）"

	case "$OS" in
	Darwin)
		have brew || die "缺少 Homebrew，请先安装：https://brew.sh"
		if [[ -n "$ver" ]]; then
			HOMEBREW_NO_AUTO_UPDATE=1 brew upgrade go || true
		else
			install_with_brew go
		fi
		;;
	Linux)
		if [[ -z "$ver" ]]; then
			install_linux_pkg golang-go || die "无法自动安装 Go，请参考 https://go.dev/dl/"
		fi
		ver="$(go_installed_version)"
		if [[ -z "$ver" ]] || ! version_ge "$ver" "${GO_MIN_MAJOR}.${GO_MIN_MINOR}"; then
			cat >&2 <<EOF
系统仓库的 Go（${ver:-未安装}）低于 ${GO_MIN_MAJOR}.${GO_MIN_MINOR}。
请手动安装官方版本后重跑本脚本：
  curl -fsSL https://go.dev/dl/go1.24.0.linux-${ARCH}.tar.gz -o /tmp/go.tgz
  sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf /tmp/go.tgz
  export PATH=/usr/local/go/bin:\$PATH
EOF
			exit 1
		fi
		;;
	*) die "不支持的系统: $OS" ;;
	esac

	ver="$(go_installed_version)"
	[[ -n "$ver" ]] && version_ge "$ver" "${GO_MIN_MAJOR}.${GO_MIN_MINOR}" ||
		die "Go 安装后版本仍不满足要求（当前 ${ver:-未安装}）"
	ok "go $ver 就绪"
}

# ------------------------------------------------------------------ ffmpeg

check_ffmpeg() {
	local missing=0
	have ffmpeg || missing=1
	have ffprobe || missing=1
	[[ "$missing" == "1" ]] && return 1
	# 转码参数固定用 libx264，因此必须真正存在这个编码器，
	# 只有 h264_videotoolbox 的 ffmpeg 无法完成多码率转码。
	ffmpeg -hide_banner -encoders 2>/dev/null | grep -q 'libx264' || return 2
	return 0
}

ensure_ffmpeg() {
	section "ffmpeg（源站多码率转码）"
	local rc=0
	check_ffmpeg || rc=$?
	if [[ "$rc" == "0" ]]; then
		ok "已安装 $(ffmpeg -version 2>/dev/null | head -1)"
		return 0
	fi
	if [[ "$rc" == "2" ]]; then
		warn "ffmpeg 存在但缺少 libx264 编码器（转码参数固定使用 libx264）"
	else
		warn "未检测到 ffmpeg/ffprobe"
	fi
	[[ "$CHECK_ONLY" == "1" ]] && die "ffmpeg 不可用，请重跑本脚本（去掉 --check）"

	case "$OS" in
	Darwin)
		have brew || die "缺少 Homebrew，请先安装：https://brew.sh"
		install_with_brew ffmpeg
		;;
	Linux) install_linux_pkg ffmpeg || die "无法自动安装 ffmpeg，请参考 https://ffmpeg.org/download.html" ;;
	esac

	rc=0
	check_ffmpeg || rc=$?
	[[ "$rc" == "0" ]] || die "ffmpeg 安装后仍不可用（缺少编码器或二进制）"
	ok "$(ffmpeg -version 2>/dev/null | head -1)"
}

# ------------------------------------------------------------------ CoreDNS

ensure_coredns() {
	section "CoreDNS（GeoDNS 验证，可选）"
	if have coredns; then
		ok "已安装 $(coredns -version 2>/dev/null | head -1 | sed 's/^CoreDNS-//')"
		return 0
	fi
	if [[ "$WITH_COREDNS" == "0" ]]; then
		warn "按参数跳过 CoreDNS；GeoDNS 配置只能用 dnsgen 生成，无法本地实测"
		return 0
	fi
	[[ "$CHECK_ONLY" == "1" ]] && {
		warn "未安装 CoreDNS（仅影响 GeoDNS 实测）"
		return 0
	}

	case "$OS" in
	Darwin) install_with_brew coredns || warn "CoreDNS 安装失败，可稍后手动 brew install coredns" ;;
	Linux) install_linux_pkg coredns || warn "CoreDNS 安装失败，可从 https://github.com/coredns/coredns/releases 获取" ;;
	esac
	have coredns && ok "$(coredns -version 2>/dev/null | head -1)" || warn "CoreDNS 仍不可用（不影响边缘/源站功能）"
}

# ------------------------------------------------------------------ 主流程

printf '\033[1mSkyCast 环境初始化\033[0m  (%s/%s)\n' "$OS" "$ARCH"
[[ "$CHECK_ONLY" == "1" ]] && printf '模式: 仅检查\n'

ensure_go
ensure_ffmpeg
ensure_coredns

section "项目自检"
cd "$ROOT"
if [[ -f go.mod ]]; then
	ok "go.mod: $(head -1 go.mod | awk '{print $2, $3, $4}')"
fi
[[ -d web ]] && ok "web/ 前端页面已就绪"
[[ -f scripts/e2e.sh ]] && ok "scripts/e2e.sh 可用（边缘 + DNS）"
[[ -f scripts/e2e-live.sh ]] && ok "scripts/e2e-live.sh 可用（推流 + 转码 + 拉流）"

if [[ "$DO_BUILD" == "1" && "$CHECK_ONLY" == "0" ]]; then
	section "构建与测试"
	go build ./... && ok "go build ./... 通过"
	go test ./... -count=1 && ok "go test ./... 通过"
fi

cat <<'EOF'

下一步：
  make build                 # 编译 edge / httpdns / origin / pushcli
  ./scripts/e2e.sh           # 边缘 + DNS 端到端
  ./scripts/e2e-live.sh      # 推流 -> 多码率转码 -> 边缘拉流
  make run-origin            # 源站（推流 + 转码 + HLS 分发 + 网页）
  然后浏览器打开 http://127.0.0.1:9100/

提示：本脚本不会修改 shell 配置。若 go/ffmpeg 不在 PATH，请自行把
      /opt/homebrew/bin（macOS）或 /usr/local/go/bin 加入 PATH。
EOF
