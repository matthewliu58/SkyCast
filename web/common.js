// 网页客户端共用工具：字节格式化、推流状态轮询、hls.js 按需加载。

function $(id) {
	return document.getElementById(id);
}

function fmtBytes(n) {
	if (!n) return "0 B";
	const units = ["B", "KB", "MB", "GB"];
	let i = 0;
	let v = n;
	while (v >= 1024 && i < units.length - 1) {
		v /= 1024;
		i++;
	}
	return `${v.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

function fmtDuration(sec) {
	sec = Math.max(0, Math.floor(sec));
	const h = Math.floor(sec / 3600);
	const m = Math.floor((sec % 3600) / 60);
	const s = sec % 60;
	const pad = (x) => String(x).padStart(2, "0");
	return h > 0 ? `${h}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`;
}

function logLine(el, msg) {
	const time = new Date().toLocaleTimeString("zh-CN", { hour12: false });
	el.textContent += `[${time}] ${msg}\n`;
	el.scrollTop = el.scrollHeight;
}

async function fetchStreams() {
	const resp = await fetch("/api/streams", { cache: "no-store" });
	if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
	return resp.json();
}

// renderStreams 把推流状态渲染到 <pre>，并每隔 2 秒刷新（页面隐藏时暂停）。
function renderStreams(el, onData) {
	let timer = null;

	const draw = async () => {
		try {
			const data = await fetchStreams();
			if (onData) onData(data);
			if (!data.streams || data.streams.length === 0) {
				el.textContent = "暂无推流。打开「推流端」开始推流。";
				return;
			}
			el.textContent = data.streams
				.map((s) => {
					const state = s.active ? `直播中 · ${fmtDuration(s.uptimeSec)}` : s.status;
					const audio = s.hasAudio ? "含音轨" : "无音轨";
					const err = s.error ? `\n  错误: ${s.error}` : "";
					// 直接给出可复制的完整拉流 URL（源站直连）与观看页链接；
					// 经 edge/relay 拉流时把主机换成对应节点地址。
					const pull = `${location.origin}${s.playlist}`;
					const watch = `${location.origin}/play.html?stream=${encodeURIComponent(s.stream)}`;
					return `${s.stream}\n  状态: ${state}\n  已接收: ${fmtBytes(s.bytesIn)} · ${audio}\n  拉流: ${pull}\n  观看: ${watch}${err}`;
				})
				.join("\n\n");
			el.textContent += `\n\n码率阶梯: ${(data.ladder || []).join(" / ")}`;
		} catch (err) {
			el.textContent = `无法读取源站状态: ${err.message}`;
		}
	};

	const loop = () => {
		draw();
		timer = setTimeout(loop, 2000);
	};
	loop();
	document.addEventListener("visibilitychange", () => {
		if (document.hidden) {
			clearTimeout(timer);
			timer = null;
		} else if (!timer) {
			loop();
		}
	});
}

// ensureHls 在需要时动态加载 hls.js；Safari 自带 HLS 支持，不需要它。
function ensureHls() {
	return new Promise((resolve, reject) => {
		if (window.Hls) return resolve(window.Hls);
		const script = document.createElement("script");
		script.src = "https://cdn.jsdelivr.net/npm/hls.js@1/dist/hls.min.js";
		script.onload = () => (window.Hls ? resolve(window.Hls) : reject(new Error("hls.js 加载后不可用")));
		script.onerror = () => reject(new Error("hls.js 加载失败（离线环境可改用 Safari 原生播放）"));
		document.head.appendChild(script);
	});
}
