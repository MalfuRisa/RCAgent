"use strict";

const { createHash, randomUUID } = require("node:crypto");
const { mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } = require("node:fs");
const { dirname, basename, join } = require("node:path");
const { Script } = require("node:vm");

function checkScripts(html, sourcePath) {
    const blocks = html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script\s*>/gi);
    let classicScripts = 0;

    for (const block of blocks) {
        const [, attributes, code] = block;
        const type = attributes.match(/\btype\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))/i);
        const kind = (type?.[1] ?? type?.[2] ?? type?.[3] ?? "").trim().toLowerCase();
        if (kind === "application/json") {
            JSON.parse(code);
            continue;
        }
        if (kind && kind !== "text/javascript" && kind !== "application/javascript") {
            continue;
        }
        if (/\bsrc\s*=/i.test(attributes) || !code.trim()) {
            continue;
        }

        const scriptStart = block.index + block[0].indexOf(">") + 1;
        const lineOffset = html.slice(0, scriptStart).split("\n").length - 1;
        new Script(code, { filename: basename(sourcePath), lineOffset });
        classicScripts += 1;
    }
    if (!classicScripts) {
        throw new Error("Expected at least one inline JavaScript block in the prototype.");
    }
}

function buildPage(sourcePath, outputPath) {
    const source = readFileSync(sourcePath, "utf8").replace(/^\uFEFF/, "");
    const entry = '<script src="app.js"></script>';
    const app = readFileSync(join(dirname(sourcePath), "app.js"), "utf8");
    if (!source.includes(entry) || /<\/script/i.test(app)) {
        throw new Error("The frontend source does not have an embeddable app.js entry.");
    }
    new Script(app, { filename: "app.js" });
    const html = source.replace(entry, () => "<script>\n" + app + "\n</script>");
    const doctype = /^<!doctype html>/i;
    if (!doctype.test(html) || !/<\/html>\s*$/i.test(html)) {
        throw new Error("RCAgent.html is missing its document boundary.");
    }
    checkScripts(html, sourcePath);

    const revision = createHash("sha256").update(html).digest("hex").slice(0, 12);
    const built = html.replace(doctype, "$&\n<!-- RCAgent build " + revision + " at " + new Date().toISOString() + " -->");
    mkdirSync(dirname(outputPath), { recursive: true });
    const temporaryPath = outputPath + "." + randomUUID() + ".tmp";
    try {
        writeFileSync(temporaryPath, built, { encoding: "utf8", flag: "wx" });
        renameSync(temporaryPath, outputPath);
    } finally {
        rmSync(temporaryPath, { force: true });
    }
    console.log("RCAgent UI build complete (" + revision + ").");
}

try {
    const [, , sourcePath, outputPath] = process.argv;
    buildPage(sourcePath, outputPath);
} catch (error) {
    console.error("RCAgent UI build failed.");
    console.error(error.stack || error.message);
    process.exitCode = 1;
}
