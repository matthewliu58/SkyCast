// 观看页逻辑：优先浏览器原生 HLS（Safari），否则按需加载 hls.js 做 ABR 播放。
(function () {
	const ui = {
		src: $("src"),
		edge: $("edge"),
		btnPlay: $("btnPlay"),
		btnOrigin: $("btnOrigin"),
		btnEdge: $("btnEdge"),
		video: $("video"),
		dot: $("dot"),
		stateText: $("stateText"),
		level: $("level"),
		resolution: $("resolution"),
		bitrate: $("bitrate"),
		buffer: $("buffer"),
		trace: $("trace"),
		levels: $("levels"),
		log: $("log"),
	};

	let hls = null;

	function setDot(kind, text) {
		ui.dot.className = "dot" + (kind ? " " + kind : "");
		ui.stateText.textContent = text;
	}

	function destroy() {
		if (hls) {
			try {
				hls.destroy();
			} catch (e) {
				/* 忽略 */
			}
			hls = null;
		}
		ui.video.removeAttribute("src");
		ui.levels.innerHTML = "";
	}

	function renderLevels(levels, current) {
		ui.levels.innerHTML = "";
		const add = (label, value) => {
			const chip = document.createElement("button");
			chip.className = "chip" + (value === current ? " on" : "");
			chip.textContent = label;
			chip.style.cursor = "pointer";
			chip.addEventListener("click", () => {
				if (hls) hls.currentLevel = value;
			});
			ui.levels.appendChild(chip);
		};
		add("自动", -1);
		(levels || []).forEach((lv, i) => {
			const kbps = Math.round((lv.bitrate || 0) / 1000);
			add(`${lv.height ? lv.height + "p" : i} · ${kbps}kbps`, i);
		});
	}

	function showLevel(index, levels) {
		const lv = index >= 0 ? levels[index] : null;
		ui.level.textContent = lv ? lv.name || `${lv.height}p` : "自动";
		ui.resolution.textContent = lv ? `${lv.width || "?"} × ${lv.height || "?"}` : "—";
		ui.bitrate.textContent = lv ? `${Math.round((lv.bitrate || 0) / 1000)} kbps` : "—";
	}

	function watchBuffer() {
		setInterval(() => {
			const v = ui.video;
			if (!v.buffered || v.buffered.length === 0) {
				ui.buffer.textContent = "—";
				return;
			}
			const end = v.buffered.end(v.buffered.length - 1);
			ui.buffer.textContent = `${Math.max(0, end - v.currentTime).toFixed(1)} s`;
		}, 1000);
	}

	async function play(url) {
		destroy();
		if (!url) return;
		setDot("", "加载中…");
		logLine(ui.log, `开始播放 ${url}`);

		// 预取一次母列表拿本次拉流的链路 ID（响应头 X-Request-ID），
		// 展示在页面上，可凭它反查 edge/relay/源站三层日志。
		try {
			const resp = await fetch(url, { cache: "no-store" });
			const trace = resp.headers.get("X-Request-ID");
			if (trace) {
				ui.trace.textContent = trace;
				logLine(ui.log, `链路 ID: ${trace}（/logs?trace=${trace} 可反查三层日志）`);
			}
		} catch (e) {
			/* 预取失败不影响后续播放 */
		}

		// Safari / iOS 原生支持 HLS，直接用 video.src 即可。
		if (ui.video.canPlayType("application/vnd.apple.mpegurl")) {
			ui.video.src = url;
			try {
				await ui.video.play();
				setDot("live", "播放中（原生 HLS）");
				logLine(ui.log, "使用浏览器原生 HLS 播放");
			} catch (e) {
				setDot("err", `播放失败：${e.message}`);
			}
			return;
		}

		let Hls;
		try {
			Hls = await ensureHls();
		} catch (e) {
			setDot("err", e.message);
			logLine(ui.log, e.message);
			return;
		}
		if (!Hls.isSupported()) {
			setDot("err", "当前浏览器不支持 MSE/HLS 播放");
			return;
		}

		hls = new Hls({
			// 直播低延迟配置：保持 3 个分片的同步距离。
			liveSyncDurationCount: 3,
			maxBufferLength: 12,
			enableWorker: true,
		});
		hls.on(Hls.Events.MANIFEST_PARSED, (_, data) => {
			logLine(ui.log, `解析到 ${data.levels.length} 档码率`);
			renderLevels(data.levels, hls.currentLevel);
			showLevel(hls.currentLevel, data.levels);
			ui.video.play().catch(() => logLine(ui.log, "自动播放被浏览器拦截，请点播放键"));
		});
		hls.on(Hls.Events.LEVEL_SWITCHED, (_, data) => {
			renderLevels(hls.levels, hls.autoLevelEnabled ? -1 : data.level);
			showLevel(data.level, hls.levels);
			setDot("live", "播放中（hls.js）");
		});
		hls.on(Hls.Events.ERROR, (_, data) => {
			if (!data.fatal) return;
			logLine(ui.log, `致命错误：${data.type} / ${data.details}`);
			// 网络类错误立即重试，媒体类错误直接销毁。
			if (data.type === Hls.ErrorTypes.NETWORK_ERROR) {
				logLine(ui.log, "尝试重新加载播放列表");
				hls.startLoad();
			} else {
				setDot("err", `播放中断：${data.details}`);
				destroy();
			}
		});
		hls.loadSource(url);
		hls.attachMedia(ui.video);
		setDot("", "连接中…");
	}

	ui.btnPlay.addEventListener("click", () => play(ui.src.value.trim()));
	// edge 地址优先级：?edge= 参数 > 输入框 > 默认 8081；拉流默认必须走 edge -> relay -> 源站。
	const urlEdge = new URLSearchParams(location.search).get("edge");
	if (urlEdge) ui.edge.value = urlEdge;
	const edgeBase = () => (ui.edge.value.trim() || "http://127.0.0.1:8081").replace(/\/+$/, "");
	ui.btnOrigin.addEventListener("click", () => {
		const name = new URLSearchParams(location.search).get("stream") || "app/demo";
		ui.src.value = `/live/${name}/master.m3u8`;
		play(ui.src.value);
	});
	ui.btnEdge.addEventListener("click", () => {
		const name = new URLSearchParams(location.search).get("stream") || "app/demo";
		ui.src.value = `${edgeBase()}/live/${name}/master.m3u8`;
		play(ui.src.value);
	});
	window.addEventListener("beforeunload", destroy);

	// 带 ?stream=<流ID> 打开页面立即起播（静音自动播放），默认走 edge -> relay -> 源站链路。
	const params = new URLSearchParams(location.search);
	const stream = params.get("stream");
	if (stream) {
		ui.src.value = `${edgeBase()}/live/${stream}/master.m3u8`;
		play(ui.src.value.trim());
	} else if (params.get("autoplay") === "1") {
		play(ui.src.value.trim());
	}
	watchBuffer();
})();
