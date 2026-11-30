// 推流页逻辑：getUserMedia/getDisplayMedia 采集 -> MediaRecorder 分片 -> WebSocket 发给源站。
(function () {
	const ui = {
		streamName: $("streamName"),
		source: $("source"),
		resolution: $("resolution"),
		bitrate: $("bitrate"),
		pushURL: $("pushURL"),
		pullURL: $("pullURL"),
		playLink: $("playLink"),
		preview: $("preview"),
		btnStart: $("btnStart"),
		btnStop: $("btnStop"),
		dot: $("dot"),
		stateText: $("stateText"),
		sent: $("sent"),
		uptime: $("uptime"),
		rate: $("rate"),
		dropped: $("dropped"),
		variants: $("variants"),
		log: $("log"),
	};

	const state = {
		ws: null,
		recorder: null,
		media: null,
		timer: null,
		startedAt: 0,
		sent: 0,
		dropped: 0,
		lastBytes: 0,
		lastAt: 0,
		stopping: false,
		streamID: "", // 源站分配的流 ID（留空推流时由服务端告知）
	};

	function streamName() {
		return (ui.streamName.value || "").trim();
	}

	function pushURL(name) {
		const proto = location.protocol === "https:" ? "wss:" : "ws:";
		const base = `${proto}//${location.host}/push`;
		// 流名留空时不带 stream 参数，由源站自动分配唯一流 ID。
		return name ? `${base}?stream=${encodeURIComponent(name)}` : base;
	}

	function refreshURL() {
		const name = streamName();
		ui.pushURL.textContent = pushURL(name);
		// 拉流 URL：流 ID 确定后（手填或源站分配）实时展示，不用自己拼。
		if (name) {
			ui.pullURL.textContent = `${location.origin}/live/${name}/master.m3u8`;
			ui.playLink.href = `/play.html?stream=${encodeURIComponent(name)}`;
			ui.playLink.hidden = false;
		} else {
			ui.pullURL.textContent = "开始推流后生成";
			ui.playLink.hidden = true;
		}
	}

	function setDot(kind, text) {
		ui.dot.className = "dot" + (kind ? " " + kind : "");
		ui.stateText.textContent = text;
	}

	function pickMimeType() {
		const candidates = [
			"video/webm;codecs=vp8,opus",
			"video/webm;codecs=vp9,opus",
			"video/webm",
			"video/mp4;codecs=avc1.42E01E,mp4a.40.2",
			"video/mp4",
		];
		if (!window.MediaRecorder) return "";
		return candidates.find((t) => MediaRecorder.isTypeSupported(t)) || "";
	}

	async function acquireMedia() {
		const [w, h] = (ui.resolution.value || "1280x720").split("x").map(Number);
		const video = { width: { ideal: w }, height: { ideal: h }, frameRate: { ideal: 30 } };

		if (!navigator.mediaDevices) {
			throw new Error("当前环境无法访问媒体设备，请用 localhost 或 HTTPS 打开");
		}
		if (ui.source.value === "screen") {
			if (!navigator.mediaDevices.getDisplayMedia) throw new Error("浏览器不支持屏幕共享");
			return navigator.mediaDevices.getDisplayMedia({ video, audio: true });
		}
		try {
			return await navigator.mediaDevices.getUserMedia({ video, audio: true });
		} catch (err) {
			logLine(ui.log, `无法获取麦克风（${err.name}），改为纯视频推流`);
			return navigator.mediaDevices.getUserMedia({ video, audio: false });
		}
	}

	function tick() {
		const now = Date.now();
		const elapsed = (now - state.startedAt) / 1000;
		ui.uptime.textContent = fmtDuration(elapsed);
		ui.sent.textContent = fmtBytes(state.sent);
		ui.dropped.textContent = String(state.dropped);

		if (state.lastAt) {
			const delta = state.sent - state.lastBytes;
			const secs = (now - state.lastAt) / 1000;
			if (secs > 0) {
				const kbps = (delta * 8) / 1000 / secs;
				ui.rate.textContent = `${kbps.toFixed(0)} kbps`;
			}
		}
		state.lastAt = now;
		state.lastBytes = state.sent;

		if (state.ws && state.ws.readyState !== WebSocket.OPEN) {
			setDot("err", "连接已断开");
		}
	}

	function renderVariants(ladder, active) {
		ui.variants.innerHTML = "";
		(ladder || []).forEach((name) => {
			const chip = document.createElement("span");
			chip.className = "chip" + (active ? " on" : "");
			chip.textContent = name;
			ui.variants.appendChild(chip);
		});
	}

	function watchServerStatus() {
		// 轮询源站状态，只取本路流的信息更新码率芯片与失败原因。
		const poll = async () => {
			try {
				const data = await fetchStreams();
				const mine = (data.streams || []).find((s) => s.stream === (state.streamID || streamName()));
				if (mine) {
					renderVariants(mine.variants, mine.active);
					if (mine.status === "failed" && mine.error) {
						setDot("err", `转码失败：${mine.error}`);
					}
				} else {
					renderVariants(data.ladder, false);
				}
			} catch (e) {
				/* 状态轮询失败不影响推流 */
			}
			if (!state.stopping && state.ws) setTimeout(poll, 2000);
		};
		poll();
	}

	async function start() {
		if (state.ws) return;
		ui.btnStart.disabled = true;
		state.stopping = false;
		state.streamID = "";
		state.sent = 0;
		state.dropped = 0;
		state.lastAt = 0;
		state.lastBytes = 0;
		ui.sent.textContent = "0 B";
		ui.uptime.textContent = "00:00";
		ui.rate.textContent = "—";
		ui.dropped.textContent = "0";

		try {
			state.media = await acquireMedia();
			ui.preview.srcObject = state.media;
			const mimeType = pickMimeType();
			if (!mimeType) throw new Error("浏览器不支持 MediaRecorder 可用格式");

			const recorder = new MediaRecorder(state.media, {
				mimeType,
				videoBitsPerSecond: Number(ui.bitrate.value),
				audioBitsPerSecond: 128000,
			});
			state.recorder = recorder;
			logLine(ui.log, `采集就绪：${mimeType}，每 500ms 一片`);

			const ws = new WebSocket(pushURL(streamName()));
			ws.binaryType = "arraybuffer";
			state.ws = ws;

			ws.onopen = () => {
				setDot("live", "推流中");
				ui.btnStop.disabled = false;
				state.startedAt = Date.now();
				recorder.start(500);
				state.timer = setInterval(tick, 1000);
				logLine(ui.log, "WebSocket 已连接，开始发送媒体数据");
				watchServerStatus();
			};
			ws.onmessage = (ev) => {
				if (typeof ev.data !== "string") return;
				logLine(ui.log, `服务端：${ev.data}`);
				// 源站自动分配流 ID 时会回「流ID: app/live-xxxx」，回填输入框并给出拉流地址。
				const m = ev.data.match(/^流ID:\s*(\S+)/);
				if (m) {
					state.streamID = m[1];
					ui.streamName.value = m[1];
					refreshURL();
					logLine(ui.log, `拉流地址：/live/${m[1]}/master.m3u8（凭此流 ID 经 edge 拉流）`);
				}
			};
			ws.onerror = () => logLine(ui.log, "WebSocket 出错");
			ws.onclose = (ev) => {
				logLine(ui.log, `连接关闭（code=${ev.code}）`);
				stop();
			};

			recorder.ondataavailable = async (ev) => {
				if (!ev.data || ev.data.size === 0) return;
				const socket = state.ws;
				if (!socket || socket.readyState !== WebSocket.OPEN) return;
				// 简单背压：积压超过 4MB 就丢片，直播场景丢帧优于无限堆积。
				if (socket.bufferedAmount > 4 * 1024 * 1024) {
					state.dropped++;
					return;
				}
				try {
					const buf = await ev.data.arrayBuffer();
					socket.send(buf);
					state.sent += buf.byteLength;
				} catch (e) {
					state.dropped++;
				}
			};
			recorder.onstop = () => logLine(ui.log, "本地录制已停止");
		} catch (err) {
			logLine(ui.log, `启动失败：${err.message}`);
			setDot("err", "启动失败");
			stop();
		}
	}

	function stop() {
		if (state.stopping) return;
		state.stopping = true;

		if (state.timer) {
			clearInterval(state.timer);
			state.timer = null;
		}
		if (state.recorder && state.recorder.state !== "inactive") {
			try {
				state.recorder.stop();
			} catch (e) {
				/* 忽略 */
			}
		}
		state.recorder = null;

		if (state.ws) {
			const ws = state.ws;
			state.ws = null;
			try {
				ws.close();
			} catch (e) {
				/* 忽略 */
			}
		}
		if (state.media) {
			state.media.getTracks().forEach((t) => t.stop());
			state.media = null;
		}
		ui.preview.srcObject = null;
		ui.btnStart.disabled = false;
		ui.btnStop.disabled = true;
		setDot("", "已停止");
		state.stopping = false;
	}

	ui.streamName.addEventListener("input", refreshURL);
	ui.btnStart.addEventListener("click", start);
	ui.btnStop.addEventListener("click", stop);
	window.addEventListener("beforeunload", stop);

	refreshURL();
	renderVariants([], false);
	logLine(ui.log, "填写参数后点击「开始推流」；流名留空则由源站自动分配流 ID");
})();
