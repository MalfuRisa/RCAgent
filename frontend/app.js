"use strict";

const byId = (id) => document.getElementById(id);
const ui = Object.fromEntries([
    "shell", "rail", "railOpen", "history", "search", "connection", "connectionCompact",
    "chatTitle", "chatScope", "stage", "feed", "composer", "question", "composerScope",
    "send", "evidenceButton", "evidenceCount", "evidencePanel", "evidenceHeading", "evidenceContent", "toast",
].map((id) => [id, byId(id)]));

const symbols = {
    brand:'<path d="M4.5 15.5l5-6 4.4 4.4 5.6-6.4"/><circle cx="4.5" cy="15.5" r="1.6" fill="currentColor"/><circle cx="9.5" cy="9.5" r="1.6" fill="currentColor"/><circle cx="13.9" cy="13.9" r="1.6" fill="currentColor"/><circle cx="19.5" cy="7.5" r="1.6" fill="currentColor"/>',
    panel:'<rect x="3" y="5" width="18" height="14" rx="2"/><path d="M9 5v14"/>',
    plus:'<path d="M12 5v14M5 12h14"/>',
    search:'<circle cx="10.5" cy="10.5" r="5.5"/><path d="M15 15l4 4"/>',
    chat:'<path d="M20 11.5a7.5 7.5 0 0 1-7.5 7.5H5l1.6-3a7.5 7.5 0 1 1 13.4-4.5Z"/>',
    archive:'<path d="M5 8v11h14V8M9 12h6"/><rect x="4" y="4" width="16" height="4" rx="1"/>',
    layers:'<path d="m3 9 9-5 9 5-9 5-9-5Zm1 4 8 4.5 8-4.5M4 17l8 4.5 8-4.5"/>',
    close:'<path d="m6 6 12 12M18 6 6 18"/>',
    chevron:'<path d="m6 9 6 6 6-6"/>',
    clock:'<circle cx="12" cy="12" r="8.5"/><path d="M12 7.5V12l3 2"/>',
    check:'<path d="m6 12 4 4 8-8"/>',
    copy:'<rect x="8" y="8" width="12" height="12" rx="2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2"/>',
    send:'<path d="M12 19V5m-5 5 5-5 5 5"/>',
    stop:'<rect x="7" y="7" width="10" height="10" rx="1" fill="currentColor"/>',
};

function icon(name) {
    return '<svg aria-hidden="true" class="icon ' + (name === "chevron" ? "chevron" : "") +
        '" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.65" stroke-linecap="round" stroke-linejoin="round">' +
        symbols[name] + "</svg>";
}

const brand = (extra) => '<span class="mark ' + extra + '">' + icon("brand") + "</span>";
const esc = (value) => String(value).replace(/[&<>"']/g, (char) => ({
    "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
})[char]);

document.querySelectorAll("[data-icon]").forEach((node) => { node.innerHTML = icon(node.dataset.icon); });

const phone = matchMedia("(max-width: 720px)");
const narrow = matchMedia("(max-width: 920px)");
const workspace = document.querySelector("main");
const number = new Intl.NumberFormat("en-US", { maximumFractionDigits: 6 });
const clock = new Intl.DateTimeFormat("en-GB", {
    timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hour12: false,
});
const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const blank = () => ({ id: null, title: "新建调查", turns: [] });
const activeRunKey = "rcagent-active-run";

let connected = false;
let model = "";
let notice = "";
let active = blank();
let history = [];
let pending = null;
let navigation = 0;
let desktopNav = true;
let mobileNav = false;
let drawer = null;
let graphObserver = null;
let toastTimer;

async function api(path, body) {
    const options = body === undefined ? {} : {
        method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
    };
    const response = await fetch("/api/" + path, {
        ...options, cache: "no-store", signal: AbortSignal.timeout(15000),
    });
    const data = await response.json();
    if (!response.ok) {
        const error = new Error(data.error || "本地服务请求失败。");
        error.status = response.status;
        throw error;
    }
    return data;
}

async function refreshHistory() {
    history = await api("incidents");
    renderHistory();
}

function setConnection(ok, details = "") {
    connected = ok;
    notice = details;
    const state = ok ? "已连接内网 MCP" : "服务未连接";
    ui.connection.textContent = state;
    ui.connectionCompact.textContent = state;
    updateInput();
}

function updateNavigation() {
    const shown = phone.matches ? mobileNav : desktopNav;
    const overlay = narrow.matches && !ui.evidencePanel.hidden;
    ui.rail.hidden = !shown;
    ui.railOpen.hidden = shown && !phone.matches;
    ui.railOpen.setAttribute("aria-expanded", String(shown));
    ui.shell.classList.toggle("nav-closed", !shown);
    ui.shell.classList.toggle("mobile-nav", phone.matches && shown);
    workspace.inert = overlay || (phone.matches && mobileNav);
    ui.rail.inert = overlay;
}

function renderHistory() {
    const query = ui.search.value.trim().toLocaleLowerCase();
    const items = history.filter((item) => item.title.toLocaleLowerCase().includes(query));
    ui.history.innerHTML = items.map((item) =>
        '<button type="button" class="history-item" data-incident="' + esc(item.id) + '" title="' + esc(item.title) + '"' +
        (active.id === item.id ? ' aria-current="true"' : "") + ">" + icon("chat") + "<span>" + esc(item.title) + "</span></button>",
    ).join("") || '<p class="history-empty">' + (query ? "没有匹配的调查" : "暂无调查记录") + "</p>";
}

function showChat(chat) {
    active = chat;
    ui.question.value = "";
    sessionStorage.setItem("rcagent-incident", chat.id || "");
    mobileNav = false;
    hideEvidence(false);
    updateNavigation();
    renderHistory();
    renderConversation(true);
}

async function selectChat(id) {
    const version = ++navigation;
    if (!id) {
        showChat(blank());
        ui.question.focus();
        return;
    }
    try {
        const chat = pending?.chat.id === id ? pending.chat : await api("incidents/" + id);
        if (version === navigation) {
            showChat(chat);
            resumeTurn(chat);
        }
    } catch (error) {
        if (version === navigation) announce("读取历史失败。 " + error.message);
    }
}

function bodyHtml(turn) {
    const citations = new Map((turn.sources || []).map((item, index) => [item.id, [item.label, index + 1]]));
    return esc(turn.body).replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>")
        .replace(/source_[a-f0-9]{32}/g, (id) => {
            if (!citations.has(id)) return '<code class="mono">' + id + "</code>";
            const [label, index] = citations.get(id);
            return '<button type="button" class="cite" aria-label="查看 ' + esc(label) + ' 的证据" data-source="' + id + '">' + index + "</button>";
        });
}

function resultLabel(turn) {
    if (turn.status === "stopping") return "正在停止";
    if (turn.finished === false || turn.status === "running") return "调查中";
    if (turn.answer_status === "clarification") return "需要补充";
    if (turn.status === "interrupted") return "已停止";
    if (turn.answer_status === "partial") return "部分结果";
    if (turn.status === "execution_error" || !turn.body) return "执行异常";
    return "";
}

function answerHtml(turn, index) {
    const status = resultLabel(turn);
    const running = turn.finished === false || turn.status === "running";
    const content = running
        ? '<p class="loading" role="status"><span class="pulse"></span>' + esc(turn.progress?.at(-1) || (status === "正在停止" ? "正在收尾…" : "正在调查…")) + "</p>"
        : bodyHtml(turn) || "本轮未生成正文。";
    const stats = [];
    if (Number.isFinite(turn.elapsed)) stats.push(turn.elapsed.toFixed(2) + " 秒");
    if (Number.isInteger(turn.business_calls)) stats.push("业务取数 " + turn.business_calls + " 次");
    const limits = (turn.limits || []).map((item) => "<li>" + esc(item) + "</li>").join("");
    const process = stats.length || limits
        ? '<details class="process"><summary>' + icon("check") + '<span class="process-label">执行记录</span><span class="process-meta">' +
            esc(stats.join(" · ")) + "</span>" + icon("chevron") + "</summary>" + (limits ? "<ul>" + limits + "</ul>" : "") + "</details>"
        : "";
    return '<article class="exchange" data-turn="' + index + '"><div class="user-row"><p class="bubble">' + esc(turn.question) +
        '</p></div><div class="assistant">' + brand("soft") + '<div class="answer"><div class="answer-head"><strong>RCAgent</strong>' +
        (status ? "<span>" + esc(status) + "</span>" : "") + '</div><div class="answer-body live-body">' + content +
        '</div><div class="answer-actions">' + process +
        (!running && turn.body ? '<button type="button" class="utility" data-copy-turn>' + icon("copy") + "复制</button>" : "") +
        "</div></div></div></article>";
}

function renderConversation(scroll = false) {
    const turns = active.turns;
    const last = turns.at(-1);
    ui.stage.classList.toggle("blank", !turns.length);
    ui.chatTitle.textContent = active.title;
    ui.chatScope.textContent = active.id || "";
    ui.chatScope.hidden = !active.id;
    ui.composerScope.textContent = active.id ? "继续当前调查" : (model || "内网调查");
    ui.question.placeholder = turns.length ? "继续追问这次调查…" : "描述你要调查的问题…";
    ui.evidenceButton.hidden = !(last?.sources?.length);
    ui.evidenceCount.textContent = last?.sources?.length || 0;
    ui.feed.innerHTML = turns.length
        ? '<div class="thread">' + turns.map(answerHtml).join("") + "</div>"
        : '<section class="welcome">' + brand("hero-mark") + "<h2>开始一次故障调查</h2><p>" +
          esc(notice || "描述异常现象、发生时间和影响对象。时间可以写成「最近 30 分钟」或北京时间起止。") + "</p></section>";
    if (scroll) ui.feed.scrollTop = ui.feed.scrollHeight;
    updateInput();
}

function updateInput() {
    const own = pending?.chat === active;
    const stop = Boolean(own && pending?.id);
    ui.question.readOnly = Boolean(own);
    ui.question.style.height = "auto";
    ui.question.style.height = Math.min(112, ui.question.scrollHeight) + "px";
    ui.send.disabled = stop ? pending.stopping : (!connected || Boolean(pending) || !ui.question.value.trim());
    ui.send.setAttribute("aria-label", stop ? "停止调查" : "发送");
    ui.send.title = stop ? "停止调查" : "发送";
    ui.send.innerHTML = icon(stop ? "stop" : "send");
}

function updateTurn(job, turn) {
    const last = job.chat.turns.at(-1);
    job.chat.turns[job.chat.turns.length - 1] = turn;
    if (turn.incident_id && !job.chat.id) {
        job.chat.id = turn.incident_id;
        if (job.chat === active) sessionStorage.setItem("rcagent-incident", turn.incident_id);
        refreshHistory().catch(() => {});
    }
    if (job.chat === active && JSON.stringify(last) !== JSON.stringify(turn)) {
        const nearEnd = ui.feed.scrollHeight - ui.feed.scrollTop - ui.feed.clientHeight < 120;
        renderConversation(nearEnd || turn.finished === true);
    }
}

async function submit(question) {
    const chat = active;
    if (!chat.id) chat.title = question.length > 38 ? question.slice(0, 38) + "…" : question;
    const job = { chat, id: null, stopping: false };
    pending = job;
    ui.question.value = "";
    chat.turns.push({ question, status: "running", finished: false });
    hideEvidence(false);
    renderConversation(true);

    try {
        const initial = await api("runs", { question, incident_id: chat.id });
        job.id = initial.run_id;
        sessionStorage.setItem(activeRunKey, job.id);
        updateTurn(job, initial);
    } catch (error) {
        chat.turns.pop();
        if (active === chat) ui.question.value = question;
        announce(error.message || "调查请求失败。");
        settleTurn(job);
        return;
    }
    await watchTurn(job);
}

function settleTurn(job) {
    if (pending !== job) return;
    pending = null;
    if (sessionStorage.getItem(activeRunKey) === job.id) sessionStorage.removeItem(activeRunKey);
    if (active === job.chat) renderConversation(true);
    else updateInput();
}

async function watchTurn(job) {
    try {
        while (pending === job) {
            await wait(850);
            let turn;
            try {
                turn = await api("runs/" + job.id);
                if (!connected) setConnection(true);
            } catch (error) {
                if (error.status === 404) {
                    updateTurn(job, { ...job.chat.turns.at(-1), status: "interrupted", finished: true,
                        answer_status: "none", body: "当前服务找不到这次运行。可以重新提交。" });
                    return;
                }
                setConnection(false, "正在尝试恢复本地连接。");
                await wait(1700);
                continue;
            }
            updateTurn(job, turn);
            if (turn.finished) break;
        }
        await refreshHistory().catch(() => {});
    } finally {
        settleTurn(job);
    }
}

function resumeTurn(chat) {
    const turn = chat.turns.at(-1);
    if (pending || turn?.finished !== false || !turn.run_id) return;
    pending = { chat, id: turn.run_id, stopping: turn.status === "stopping" };
    sessionStorage.setItem(activeRunKey, turn.run_id);
    updateInput();
    watchTurn(pending).catch((error) => announce(error.message));
}

async function restorePendingRun() {
    const id = sessionStorage.getItem(activeRunKey);
    if (!id) return false;
    try {
        const turn = await api("runs/" + id);
        if (navigation || pending) return false;
        if (turn.incident_id) {
            await selectChat(turn.incident_id);
        } else {
            showChat({ ...blank(), title: turn.question, turns: [turn] });
            resumeTurn(active);
        }
        if (!pending) sessionStorage.removeItem(activeRunKey);
        return active.turns.length > 0;
    } catch (error) {
        if (error.status === 404) sessionStorage.removeItem(activeRunKey);
        else announce("恢复调查时遇到问题。 " + error.message);
        return false;
    }
}

ui.composer.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (pending?.chat === active && pending.id) {
        const job = pending;
        job.stopping = true;
        updateInput();
        try {
            await api("runs/" + job.id + "/cancel", {});
        } catch (error) {
            job.stopping = false;
            updateInput();
            announce(error.message);
        }
        return;
    }
    if (!connected || pending) return;
    const question = ui.question.value.trim();
    if (question) await submit(question);
});

ui.question.addEventListener("input", updateInput);
ui.question.addEventListener("keydown", (event) => {
    if (event.key !== "Enter" || event.shiftKey || event.isComposing || event.keyCode === 229) return;
    event.preventDefault();
    if (!pending && connected && ui.question.value.trim()) ui.composer.requestSubmit();
});
ui.search.addEventListener("input", renderHistory);

function hideEvidence(restoreFocus = true) {
    if (ui.evidencePanel.hidden) return;
    const opener = drawer?.opener;
    graphObserver?.disconnect();
    drawer = null;
    ui.evidencePanel.hidden = true;
    ui.evidenceButton.setAttribute("aria-expanded", "false");
    ui.shell.classList.remove("with-evidence");
    updateNavigation();
    if (restoreFocus && opener?.isConnected) opener.focus();
}

function showEvidence(turn, id, opener) {
    if (!turn?.run_id || !turn.sources?.length) return;
    mobileNav = false;
    drawer = { turn, id, opener };
    ui.evidencePanel.hidden = false;
    ui.evidenceButton.setAttribute("aria-expanded", "true");
    ui.shell.classList.add("with-evidence");
    updateNavigation();
    ui.evidenceHeading.focus();
    loadEvidence();
}

async function loadEvidence() {
    const current = drawer;
    graphObserver?.disconnect();
    const tabs = current.turn.sources.map((source) =>
        '<button type="button" aria-pressed="' + (source.id === current.id) + '" data-source-tab="' + esc(source.id) + '">' +
        esc(source.label) + "</button>",
    ).join("");
    const prefix = '<div class="tabs" aria-label="证据来源">' + tabs + "</div>";
    ui.evidenceContent.innerHTML = prefix + '<p class="connection-note">正在读取本轮回执…</p>';
    try {
        const data = await api("runs/" + current.turn.run_id + "/sources/" + current.id);
        if (drawer !== current) return;
        ui.evidenceContent.innerHTML = prefix +
            '<div class="source-head"><p>' + esc(data.origin_turn ? "历史证据 · 第 " + data.origin_turn + " 轮" : "本轮取得") +
            "</p><h3>" + esc(data.label) + "</h3><p>" + esc(data.tool || "") + "</p></div>" +
            (data.chart ? '<figure class="plot"><figcaption>' + esc(data.chart.metric + " · " + data.chart.unit) +
                '</figcaption><canvas id="curve" role="img" aria-label="证据分钟曲线"></canvas></figure>' : "") +
            '<details class="raw-details"' + (data.chart ? "" : " open") + "><summary>" + icon("chevron") +
            (data.truncated ? "回执预览（已截断）" : "回执原文") + '</summary><pre id="rawSource">' + esc(data.preview) + "</pre></details>";
        if (data.chart) {
            const canvas = byId("curve");
            graphObserver = new ResizeObserver(() => drawCurve(canvas, data.chart.points));
            graphObserver.observe(canvas);
            drawCurve(canvas, data.chart.points);
        }
    } catch (error) {
        if (drawer === current) ui.evidenceContent.innerHTML = prefix + '<p class="connection-note">' + esc(error.message) + "</p>";
    }
}

function drawCurve(canvas, points) {
    const width = canvas.clientWidth, height = canvas.clientHeight;
    if (!width || !height) return;
    const ratio = window.devicePixelRatio || 1;
    canvas.width = Math.round(width * ratio);
    canvas.height = Math.round(height * ratio);
    const ctx = canvas.getContext("2d");
    ctx.scale(ratio, ratio);
    const values = points.map((p) => p[1]).filter(Number.isFinite);
    const min = Math.min(0, ...values), max = Math.max(...values);
    const left = 47, right = width - 9, top = 12, bottom = height - 20;
    const start = points[0][0], end = points.at(-1)[0];
    const x = (time) => left + (time - start) * (right - left) / (end - start || 1);
    const y = (value) => bottom - (value - min) * (bottom - top) / (max - min || 1);
    ctx.font = '10px "Segoe UI", sans-serif';
    ctx.fillStyle = "#576960";
    ctx.strokeStyle = "#dce7df";
    ctx.textAlign = "right";
    for (const tick of new Set([min, (min + max) / 2, max])) {
        const line = y(tick);
        ctx.beginPath(); ctx.moveTo(left, line); ctx.lineTo(right, line); ctx.stroke();
        ctx.fillText(number.format(tick), left - 4, line + 3, left - 4);
    }
    ctx.textAlign = "left";
    const time = (stamp) => clock.format(new Date(stamp < 100000000000 ? stamp * 1000 : stamp));
    ctx.fillText(time(start), left, bottom + 15);
    ctx.textAlign = "right";
    ctx.fillText(time(end), right, bottom + 15);
    ctx.beginPath();
    ctx.strokeStyle = "#32715b";
    ctx.lineWidth = 1.7;
    let connected = false;
    for (const [stamp, value] of points) {
        if (!Number.isFinite(value)) { connected = false; continue; }
        if (connected) ctx.lineTo(x(stamp), y(value));
        else ctx.moveTo(x(stamp), y(value));
        connected = true;
    }
    ctx.stroke();
}

function announce(text) {
    clearTimeout(toastTimer);
    ui.toast.textContent = text;
    ui.toast.hidden = false;
    toastTimer = setTimeout(() => { ui.toast.hidden = true; }, 4000);
}

byId("newChat").addEventListener("click", () => selectChat(null));
byId("railClose").addEventListener("click", () => {
    if (phone.matches) mobileNav = false;
    else desktopNav = false;
    updateNavigation();
    ui.railOpen.focus();
});
ui.railOpen.addEventListener("click", () => {
    if (phone.matches) mobileNav = true;
    else desktopNav = true;
    hideEvidence(false);
    updateNavigation();
    byId("newChat").focus();
});
byId("closeEvidence").addEventListener("click", () => hideEvidence());
byId("veil").addEventListener("click", () => {
    if (drawer) hideEvidence();
    else { mobileNav = false; updateNavigation(); ui.railOpen.focus(); }
});
ui.evidenceButton.addEventListener("click", () => {
    if (drawer) { hideEvidence(); return; }
    const turn = active.turns.at(-1);
    if (turn?.sources?.length) showEvidence(turn, turn.sources[0].id, ui.evidenceButton);
});

document.addEventListener("click", async (event) => {
    const button = event.target.closest("button");
    if (!button) return;
    if (button.dataset.incident) await selectChat(button.dataset.incident);
    if (button.dataset.source) {
        const turn = active.turns[Number(button.closest("[data-turn]").dataset.turn)];
        showEvidence(turn, button.dataset.source, button);
    }
    if (button.dataset.sourceTab && drawer) {
        drawer = { ...drawer, id: button.dataset.sourceTab };
        await loadEvidence();
    }
    if (button.hasAttribute("data-copy-turn")) {
        const turn = active.turns[Number(button.closest("[data-turn]").dataset.turn)];
        try {
            await navigator.clipboard.writeText(turn.body);
            announce("已复制");
        } catch {
            announce("可选中答复文字后复制。");
        }
    }
});

document.addEventListener("keydown", (event) => {
    if (event.key === "Escape") {
        if (drawer) hideEvidence();
        else if (mobileNav) { mobileNav = false; updateNavigation(); ui.railOpen.focus(); }
    }
    if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        if (phone.matches) mobileNav = true;
        else desktopNav = true;
        hideEvidence(false);
        updateNavigation();
        ui.search.focus();
    }
});
phone.addEventListener("change", updateNavigation);
narrow.addEventListener("change", updateNavigation);

async function start() {
    updateNavigation();
    renderConversation();
    try {
        const health = await api("health");
        model = health.model;
        setConnection(health.ready);
        renderConversation();
        await refreshHistory();
        if (navigation || pending) return;
        if (await restorePendingRun() || navigation || pending) return;
        const last = sessionStorage.getItem("rcagent-incident");
        if (history.some((chat) => chat.id === last)) await selectChat(last);
    } catch {
        setConnection(false, "请双击仓库根目录的启动RCAgent.cmd，从启动窗口打开已连接内网的页面。");
        renderConversation();
    }
}
start();
