// BB Cast 托管环境回源代理（Node.js 20）
// 托管平台的 FunctionWeb 只暴露一个 Node 进程端口：这里把全部 HTTP 请求与
// WebSocket 升级原样转发给同机回环上的 Go 后端，并额外暴露 /ca.crt 供设备入网取 CA。
"use strict";

const http = require("http");
const net = require("net");
const fs = require("fs");

const PORT = Number(process.env.PORT || 8000);
const BACKEND_HOST = "127.0.0.1";
const BACKEND_PORT = Number(process.env.BBCAST_BACKEND_PORT || 19701);
const CA_FILE = process.env.BBCAST_CA_FILE || "";

function serveCA(res) {
  if (!CA_FILE) { res.writeHead(404, { "Content-Type": "text/plain" }); res.end("no ca"); return; }
  fs.readFile(CA_FILE, (err, buf) => {
    if (err) { res.writeHead(404, { "Content-Type": "text/plain" }); res.end("no ca"); return; }
    res.writeHead(200, {
      "Content-Type": "application/x-x509-ca-cert",
      "Content-Length": buf.length,
      "Cache-Control": "no-store",
    });
    res.end(buf);
  });
}

function forwardHeaders(headers) {
  const out = Object.assign({}, headers);
  out["x-forwarded-proto"] = "https";
  out["x-forwarded-host"] = headers.host || "";
  return out;
}

const server = http.createServer((req, res) => {
  const p = req.url.split("?")[0];
  if (p === "/ca.crt") { if (req.method === "GET" || req.method === "HEAD") { serveCA(res); return; } }

  const up = http.request(
    {
      host: BACKEND_HOST,
      port: BACKEND_PORT,
      method: req.method,
      path: req.url,
      headers: forwardHeaders(req.headers),
    },
    (upRes) => {
      res.writeHead(upRes.statusCode || 502, upRes.headers);
      upRes.pipe(res);
    }
  );
  up.on("error", (e) => {
    if (!res.headersSent) {
      res.writeHead(502, { "Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store" });
    }
    res.end("bad gateway: " + e.message);
  });
  req.on("error", () => up.destroy());
  req.pipe(up);
});

// 大文件（APK/视频）下载需要设备先直传媒体库，放宽 Node 默认 5 分钟的请求超时
server.requestTimeout = 30 * 60 * 1000;
server.headersTimeout = 60 * 1000;

// WebSocket / 任意 Upgrade：拿到原始握手请求后直接透传字节流
server.on("upgrade", (req, socket, head) => {
  const up = net.connect(BACKEND_PORT, BACKEND_HOST, () => {
    let raw = req.method + " " + req.url + " HTTP/1.1\r\n";
    const h = forwardHeaders(req.headers);
    h.connection = "Upgrade";
    h.upgrade = req.headers.upgrade || "websocket";
    for (const k of Object.keys(h)) {
      const v = h[k];
      if (Array.isArray(v)) v.forEach((x) => { raw += k + ": " + x + "\r\n"; });
      else if (v !== undefined) raw += k + ": " + v + "\r\n";
    }
    raw += "\r\n";
    up.write(raw);
    if (head && head.length) up.write(head);
    socket.pipe(up);
    up.pipe(socket);
  });
  up.on("error", () => socket.destroy());
  socket.on("error", () => up.destroy());
});

server.listen(PORT, "0.0.0.0", () => {
  console.log("[bbcast] proxy listening on 0.0.0.0:" + PORT + " -> " + BACKEND_HOST + ":" + BACKEND_PORT);
});
