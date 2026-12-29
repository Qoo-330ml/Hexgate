#!/usr/bin/env node
/**
 * End-to-end verification for both `server.mjs` and `worker.js`:
 * - AES-256-GCM `sealed_ticket` wire contract (identical to Rust `seal_edge_ticket`)
 * - HMAC-SHA256 `signed_id` wire contract (identical to Rust `sign_edge_file_id`)
 * - Live Range & HEAD streaming against a mock Google Drive v3 API server
 * - Security checks: tampered ticket (403), expired ticket (410), SSRF origin rejection (403)
 */

import assert from "node:assert/strict";
import crypto from "node:crypto";
import http from "node:http";
import { createEdgeServer, deriveEdgeAesKey, openSealedTicket, verifySignedFileId } from "./server.mjs";
import workerModule from "./worker.js";

const SECRET = "hexgate-edge-secret-2026";
const MEDIA_BYTES = Buffer.from("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", "utf8");

function sealTicketNode(secret, payload) {
  const key = deriveEdgeAesKey(secret);
  const iv = crypto.randomBytes(12);
  const cipher = crypto.createCipheriv("aes-256-gcm", key, iv);
  const ct = Buffer.concat([cipher.update(JSON.stringify(payload), "utf8"), cipher.final()]);
  const tag = cipher.getAuthTag();
  return Buffer.concat([iv, ct, tag]).toString("base64url");
}

function signFileIdNode(secret, fileId, exp, abuse) {
  const msg = `v1:${fileId}:${exp}:${abuse ? "1" : "0"}`;
  return crypto.createHmac("sha256", secret.trim()).update(msg, "utf8").digest("hex");
}

function startMockGoogleServer() {
  return new Promise(resolve => {
    const server = http.createServer((req, res) => {
      const url = new URL(req.url, "http://127.0.0.1");
      if (req.method === "POST" && url.pathname === "/token") {
        const body = JSON.stringify({ access_token: "ya29.edge_refreshed", expires_in: 3600 });
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(body);
        return;
      }
      if (url.pathname === "/drive/v3/files/file_4k") {
        const auth = req.headers.authorization || "";
        if (auth !== "Bearer ya29.sealed_tok" && auth !== "Bearer ya29.edge_refreshed") {
          res.writeHead(401, { "Content-Type": "application/json" });
          res.end(JSON.stringify({ error: "unauthorized" }));
          return;
        }
        const range = req.headers.range;
        if (range && /^bytes=(\d+)-(\d*)$/.test(range)) {
          const [, startStr, endStr] = range.match(/^bytes=(\d+)-(\d*)$/);
          const start = Number(startStr);
          const end = endStr ? Math.min(Number(endStr), MEDIA_BYTES.length - 1) : MEDIA_BYTES.length - 1;
          const chunk = MEDIA_BYTES.subarray(start, end + 1);
          res.writeHead(206, {
            "Content-Type": "video/x-matroska",
            "Content-Length": String(chunk.length),
            "Content-Range": `bytes ${start}-${end}/${MEDIA_BYTES.length}`,
            "Accept-Ranges": "bytes",
          });
          if (req.method === "HEAD") res.end();
          else res.end(chunk);
          return;
        }
        res.writeHead(200, {
          "Content-Type": "video/x-matroska",
          "Content-Length": String(MEDIA_BYTES.length),
          "Accept-Ranges": "bytes",
        });
        if (req.method === "HEAD") res.end();
        else res.end(MEDIA_BYTES);
        return;
      }
      res.writeHead(404);
      res.end("not found");
    });
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      resolve({ server, baseUrl: `http://127.0.0.1:${addr.port}` });
    });
  });
}

async function run() {
  const { server: mockGoogle, baseUrl: googleBase } = await startMockGoogleServer();
  const env = {
    EDGE_SECRET: SECRET,
    GD_API_BASE: googleBase,
    ALLOWED_API_ORIGINS: googleBase,
    GD_OAUTH_TOKEN_URL: `${googleBase}/token`,
    GD_CLIENT_ID: "cid",
    GD_CLIENT_SECRET: "csec",
    GD_REFRESH_TOKEN: "rtok",
  };

  const edgeServer = createEdgeServer(env);
  await new Promise(r => edgeServer.listen(0, "127.0.0.1", r));
  const edgeBase = `http://127.0.0.1:${edgeServer.address().port}`;

  try {
    const nowSec = Math.floor(Date.now() / 1000);
    const ticket = sealTicketNode(SECRET, {
      v: 1,
      fid: "file_4k",
      tok: "ya29.sealed_tok",
      exp: nowSec + 1800,
      name: "盗梦空间.2160p.mkv",
      abuse: true,
      api: googleBase,
    });

    // 0. Crypto helpers sanity
    const decoded = openSealedTicket(SECRET, ticket);
    assert.equal(decoded.fid, "file_4k");
    assert.equal(decoded.tok, "ya29.sealed_tok");
    const sig = signFileIdNode(SECRET, "file_4k", nowSec + 1800, true);
    assert.equal(verifySignedFileId(SECRET, "file_4k", nowSec + 1800, true, sig), true);
    assert.equal(verifySignedFileId(SECRET, "file_4k", nowSec + 1800, false, sig), false);

    // 1. Standalone server: healthz
    const healthRes = await fetch(`${edgeBase}/healthz`);
    assert.equal(healthRes.status, 200);
    const healthJson = await healthRes.json();
    assert.equal(healthJson.ok, true);
    assert.equal(healthJson.configured, true);
    assert.equal(healthJson.signed_id_ready, true);

    // 2. Standalone server: sealed_ticket Range streaming
    const rangeRes = await fetch(`${edgeBase}/p/${ticket}/${encodeURIComponent("盗梦空间.2160p.mkv")}`, {
      headers: { Range: "bytes=10-19" },
    });
    assert.equal(rangeRes.status, 206);
    assert.equal(rangeRes.headers.get("content-range"), `bytes 10-19/${MEDIA_BYTES.length}`);
    assert.match(rangeRes.headers.get("content-disposition") || "", /filename\*=UTF-8''/);
    assert.equal(await rangeRes.text(), "ABCDEFGHIJ");

    // 3. Standalone server: signed_id full streaming (with OAuth token refresh)
    const exp = nowSec + 900;
    const signedSig = signFileIdNode(SECRET, "file_4k", exp, true);
    const signedRes = await fetch(
      `${edgeBase}/f/file_4k/Movie.mkv?exp=${exp}&abuse=1&sig=${signedSig}`,
    );
    assert.equal(signedRes.status, 200);
    assert.equal(await signedRes.text(), MEDIA_BYTES.toString("utf8"));

    // 4. Standalone server: expired ticket -> 410, tampered -> 403, disallowed api origin -> 403
    const expiredTicket = sealTicketNode(SECRET, {
      v: 1,
      fid: "file_4k",
      tok: "ya29.sealed_tok",
      exp: nowSec - 10,
      api: googleBase,
    });
    assert.equal((await fetch(`${edgeBase}/p/${expiredTicket}/a.mkv`)).status, 410);
    assert.equal((await fetch(`${edgeBase}/p/${ticket.slice(0, -2)}AA/a.mkv`)).status, 403);
    const ssrfTicket = sealTicketNode(SECRET, {
      v: 1,
      fid: "file_4k",
      tok: "ya29.sealed_tok",
      exp: nowSec + 600,
      api: "https://evil.example.com",
    });
    assert.equal((await fetch(`${edgeBase}/p/${ssrfTicket}/a.mkv`)).status, 403);

    // 5. Cloudflare Worker module (`worker.js`) direct fetch invocation (Web Crypto API)
    const workerHealth = await workerModule.fetch(new Request("https://edge.test/healthz"), env);
    assert.equal(workerHealth.status, 200);

    const workerRange = await workerModule.fetch(
      new Request(`https://edge.test/p/${ticket}/Movie.mkv`, { headers: { Range: "bytes=0-9" } }),
      env,
    );
    assert.equal(workerRange.status, 206);
    assert.equal(await workerRange.text(), "0123456789");

    const workerSigned = await workerModule.fetch(
      new Request(`https://edge.test/f/file_4k/Movie.mkv?exp=${exp}&abuse=1&sig=${signedSig}`),
      env,
    );
    assert.equal(workerSigned.status, 200);
    assert.equal(await workerSigned.text(), MEDIA_BYTES.toString("utf8"));

    const workerBadSig = await workerModule.fetch(
      new Request(`https://edge.test/f/file_4k/Movie.mkv?exp=${exp}&abuse=1&sig=${"0".repeat(64)}`),
      env,
    );
    assert.equal(workerBadSig.status, 403);

    console.log("ALL EDGE PROXY TESTS PASSED (standalone server.mjs + Cloudflare worker.js)");
  } finally {
    edgeServer.close();
    mockGoogle.close();
  }
}

run().catch(err => {
  console.error(err);
  process.exit(1);
});
