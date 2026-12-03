"use strict";

const { execFile, spawn } = require("node:child_process");
const { readFileSync } = require("node:fs");
const path = require("node:path");
const { createInterface } = require("node:readline");
const { setTimeout: delay } = require("node:timers/promises");

const repo = path.dirname(__dirname);
const manifest = JSON.parse(readFileSync(path.join(repo, "local_testing", "intranet_acceptance", "manifest.json"), "utf8"));
const origin = "http://127.0.0.1:8765";
const args = process.argv.slice(2);
const check = args.includes("--check");
const wsl = ["-d", manifest.distro, "-u", "root", "--cd", repo, "--exec"];

async function ready() {
    try {
        const reply = await fetch(origin + "/api/health", { signal: AbortSignal.timeout(500) });
        const data = reply.ok && await reply.json();
        return data?.service === "rcagent-web" && data.ready === true;
    } catch {
        return false;
    }
}

function openPage() {
    console.log("RCAgent: " + origin);
    if (!args.includes("--no-browser")) {
        execFile("rundll32.exe", ["url.dll,FileProtocolHandler", origin], { windowsHide: true }, (error) => {
            if (error) console.error("Please open " + origin + " in your browser.");
        });
    }
}

async function start() {
    if (await ready()) {
        if (!check) openPage();
        else console.log("RCAGENT_WEB_CHECK_OK (running)");
        return;
    }

    const argv = [...wsl, manifest.python, "-B", "-u", "-m", "frontend.web_app"];
    if (check) argv.push("--check-only");
    const child = spawn("wsl.exe", argv, { windowsHide: true, stdio: ["ignore", "pipe", "inherit"] });
    let pid;
    let failed = false;
    let stopping = false;
    const stop = () => {
        if (stopping || child.exitCode !== null) return;
        stopping = true;
        if (pid) {
            execFile("wsl.exe", [...wsl, "kill", "-TERM", pid], { windowsHide: true }, (error) => {
                if (error) child.kill();
            });
        } else {
            child.kill();
        }
    };
    const completion = new Promise((resolve, reject) => {
        child.once("error", reject);
        child.once("close", resolve);
    });
    process.on("SIGINT", stop);
    process.on("SIGTERM", stop);

    createInterface({ input: child.stdout }).on("line", async (line) => {
        const match = /^RCAGENT_WEB_PID (\d+)$/.exec(line);
        if (match) { pid = match[1]; return; }
        if (line !== "RCAGENT_WEB_READY " + origin) { console.log(line); return; }

        for (let attempt = 0; attempt < 15 && !stopping; attempt += 1) {
            if (await ready()) {
                openPage();
                console.log("Press Ctrl+C here to stop RCAgent.");
                return;
            }
            await delay(250);
        }
        if (stopping) return;
        console.error("The Web service started in WSL, but Windows cannot reach " + origin + ".");
        failed = true;
        stop();
    });

    try {
        const exitCode = await completion;
        process.exitCode = failed ? 1 : (stopping ? 0 : (exitCode ?? 1));
    } finally {
        process.removeListener("SIGINT", stop);
        process.removeListener("SIGTERM", stop);
    }
}

start().catch((error) => {
    console.error("Could not start RCAgent: " + error.message);
    process.exitCode = 1;
});
