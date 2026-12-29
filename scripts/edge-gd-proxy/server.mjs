#!/usr/bin/env node
/**
 * Hexgate Google Drive Edge 302 Proxy — Standalone Lightweight Service
 *
 * Zero-dependency Node.js 20+ streaming HTTP server sharing the exact same wire contract
 * as `worker.js` and Hexgate's Rust `GoogleDriveDriver`:
 *   - GET|HEAD /p/<ticket>/<optional_filename>              (`sealed_ticket`, AES-256-GCM, stateless)
 *   - GET|HEAD /f/<file_id>/<optional_filename>?exp=&abuse=&sig= (`signed_id`, HMAC-SHA256)
 *   - GET /healthz
 *
 * Why use the standalone service instead of Cloudflare Worker?
 *   - Ideal for high-bandwidth overseas VPS / Oracle / Hetzner / Hong Kong / Japan nodes
 *   - No Cloudflare Worker daily request cap or CPU subrequest limits
 *   - Supports both OAuth2 AND Service Account JSON (RS256 JWT) in `signed_id` mode
 *
 * Environment variables:
 *   EDGE_SECRET              (required) Shared secret matching Hexgate `edge_proxy_secret`
 *   PORT                     (optional, default: 8787)
 *   HOST                     (optional, default: 0.0.0.0)
 *   ALLOWED_API_ORIGINS      (optional) Comma-separated extra upstream origins
 *   GD_API_BASE              (optional, default: https://www.googleapis.com)
 *   GD_OAUTH_TOKEN_URL       (optional, default: https://oauth2.googleapis.com/token)
 *   GD_CLIENT_ID             (optional, signed_id OAuth2 mode)
 *   GD_CLIENT_SECRET         (optional, signed_id OAuth2 mode)
 *   GD_REFRESH_TOKEN         (optional, signed_id OAuth2 mode)
 *   GD_SERVICE_ACCOUNT_JSON  (optional, signed_id Service Account JSON string)
 *   GD_SERVICE_ACCOUNT_FILE  (optional, path to Service Account .json file)
 *   GD_IMPERSONATE_EMAIL     (optional, Workspace DWD subject email for Service Account)
 */

import http from "node:http";
import crypto from "node:crypto";
import fs from "node:fs";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";

const KEY_PREFIX = "hexgate-gd-edge-v1:";
const DEFAULT_GD_API_BASE = "https://www.googleapis.com";
const DEFAULT_GD_TOKEN_URL = "https://oauth2.googleapis.com/token";
const DEFAULT_GD_SCOPE = "https://www.googleapis.com/auth/drive";

export function deriveEdgeAesKey(secret) {
  return crypto
    .createHash("sha256")
    .update(KEY_PREFIX + secret.trim(), "utf8")
    .digest();
}

export function openSealedTicket(secret, ticket) {
  const cleanSecret = (secret || "").trim();
  if (!cleanSecret) {
    throw new Error("EDGE_SECRET is empty");
  }
  const raw = Buffer.from(ticket.trim(), "base64url");
  if (raw.length < 12 + 16) {
    throw new Error("ticket too short");
  }
  const iv = raw.subarray(0, 12);
  const tag = raw.subarray(raw.length - 16);
  const ciphertext = raw.subarray(12, raw.length - 16);

  const key = deriveEdgeAesKey(cleanSecret);
  const decipher = crypto.createDecipheriv("aes-256-gcm", key, iv);
  decipher.setAuthTag(tag);
  const plaintext = Buffer.concat([decipher.update(ciphertext), decipher.final()]);
  const payload = JSON.parse(plaintext.toString("utf8"));

  if (!payload || payload.v !== 1) {
    throw new Error("unsupported ticket version");
  }
  if (typeof payload.fid !== "string" || !payload.fid.trim()) {
    throw new Error("missing file id");
  }
  if (typeof payload.tok !== "string" || !payload.tok.trim()) {
    throw new Error("missing token");
  }
  if (typeof payload.exp !== "number" || !Number.isFinite(payload.exp)) {
    throw new Error("missing exp");
  }
  return payload;
}

export function verifySignedFileId(secret, fileId, exp, abuse, sigHex) {
  const cleanSecret = (secret || "").trim();
  const cleanSig = (sigHex || "").trim().toLowerCase();
  if (!cleanSecret || !/^[0-9a-f]{64}$/.test(cleanSig)) {
    return false;
  }
  const msg = `v1:${fileId}:${exp}:${abuse ? "1" : "0"}`;
  const expected = crypto.createHmac("sha256", cleanSecret).update(msg, "utf8").digest();
  const provided = Buffer.from(cleanSig, "hex");
  if (expected.length !== provided.length) return false;
  return crypto.timingSafeEqual(expected, provided);
}

function resolveAllowedApiBase(rawApi, env) {
  const candidate = (rawApi || "").trim().replace(/\/+$/, "") || DEFAULT_GD_API_BASE;
  let parsed;
  try {
    parsed = new URL(candidate);
  } catch {
    return null;
  }
  const allowed = new Set([new URL(DEFAULT_GD_API_BASE).origin]);
  if (env.GD_API_BASE) {
    try {
      allowed.add(new URL(env.GD_API_BASE.trim()).origin);
    } catch {
      // ignore
    }
  }
  if (env.ALLOWED_API_ORIGINS) {
    for (const item of env.ALLOWED_API_ORIGINS.split(",")) {
      const s = item.trim();
      if (!s) continue;
      try {
        allowed.add(new URL(s).origin);
      } catch {
        // ignore
      }
    }
  }
  if (!allowed.has(parsed.origin)) {
    return null;
  }
  return `${parsed.origin}${parsed.pathname.replace(/\/+$/, "")}`;
}

function buildContentDisposition(filename) {
  const clean = (filename || "").replace(/[\r\n]/g, "").trim();
  if (!clean) return null;
  const asciiFallback = clean.replace(/[^\x20-\x7e]/g, "_").replace(/["\\]/g, "_");
  const utf8Encoded = encodeURIComponent(clean).replace(
    /[!'()*]/g,
    c => `%${c.charCodeAt(0).toString(16).toUpperCase()}`,
  );
  return `inline; filename="${asciiFallback || "media"}"; filename*=UTF-8''${utf8Encoded}`;
}

function safeDecodeURIComponent(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

function createTokenProvider(env) {
  let cached = { accessToken: "", expiresAtMs: 0 };
  let inflight = null;

  function loadServiceAccount() {
    const rawJson = (env.GD_SERVICE_ACCOUNT_JSON || "").trim();
    if (rawJson) return JSON.parse(rawJson);
    const filePath = (env.GD_SERVICE_ACCOUNT_FILE || "").trim();
    if (filePath) return JSON.parse(fs.readFileSync(filePath, "utf8"));
    return null;
  }

  async function refreshToken() {
    const now = Date.now();
    const sa = loadServiceAccount();
    if (sa && sa.client_email && sa.private_key) {
      const tokenUri = (sa.token_uri || env.GD_OAUTH_TOKEN_URL || DEFAULT_GD_TOKEN_URL).trim();
      const iat = Math.floor(now / 1000);
      const header = Buffer.from(JSON.stringify({ alg: "RS256", typ: "JWT" })).toString("base64url");
      const claims = {
        iss: sa.client_email,
        scope: DEFAULT_GD_SCOPE,
        aud: tokenUri,
        iat,
        exp: iat + 3600,
      };
      if (env.GD_IMPERSONATE_EMAIL && env.GD_IMPERSONATE_EMAIL.trim()) {
        claims.sub = env.GD_IMPERSONATE_EMAIL.trim();
      }
      const payload = Buffer.from(JSON.stringify(claims)).toString("base64url");
      const signingInput = `${header}.${payload}`;
      const signature = crypto
        .sign("RSA-SHA256", Buffer.from(signingInput, "utf8"), sa.private_key)
        .toString("base64url");
      const assertion = `${signingInput}.${signature}`;

      const body = new URLSearchParams({
        grant_type: "urn:ietf:params:oauth:grant-type:jwt-bearer",
        assertion,
      });
      const resp = await fetch(tokenUri, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: body.toString(),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok || !data.access_token) {
        throw new Error(`SA token exchange failed: ${data.error_description || data.error || resp.status}`);
      }
      const expiresIn = Number(data.expires_in) || 3500;
      cached = { accessToken: String(data.access_token), expiresAtMs: now + expiresIn * 1000 };
      return cached.accessToken;
    }

    const clientId = (env.GD_CLIENT_ID || "").trim();
    const clientSecret = (env.GD_CLIENT_SECRET || "").trim();
    const refreshTok = (env.GD_REFRESH_TOKEN || "").trim();
    if (!clientId || !clientSecret || !refreshTok) {
      throw new Error(
        "signed_id mode requires either GD_CLIENT_ID/GD_CLIENT_SECRET/GD_REFRESH_TOKEN or GD_SERVICE_ACCOUNT_JSON/FILE",
      );
    }
    const tokenUrl = (env.GD_OAUTH_TOKEN_URL || DEFAULT_GD_TOKEN_URL).trim();
    const body = new URLSearchParams({
      client_id: clientId,
      client_secret: clientSecret,
      refresh_token: refreshTok,
      grant_type: "refresh_token",
    });
    const resp = await fetch(tokenUrl, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: body.toString(),
    });
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok || !data.access_token) {
      throw new Error(`OAuth token refresh failed: ${data.error_description || data.error || resp.status}`);
    }
    const expiresIn = Number(data.expires_in) || 3500;
    cached = { accessToken: String(data.access_token), expiresAtMs: now + expiresIn * 1000 };
    return cached.accessToken;
  }

  return async function getAccessToken() {
    if (cached.accessToken && cached.expiresAtMs - 60_000 > Date.now()) {
      return cached.accessToken;
    }
    if (!inflight) {
      inflight = refreshToken().finally(() => {
        inflight = null;
      });
    }
    return inflight;
  };
}

function sendJson(res, status, obj) {
  const body = JSON.stringify(obj);
  res.writeHead(status, {
    "Content-Type": "application/json; charset=utf-8",
    "Content-Length": Buffer.byteLength(body),
    "Cache-Control": "no-store",
    "X-Robots-Tag": "noindex",
  });
  res.end(body);
}

export function createEdgeServer(env = process.env) {
  const getAccessToken = createTokenProvider(env);

  async function proxyDriveMedia(req, res, { apiBase, fileId, accessToken, abuse, filename }) {
    const upstreamUrl =
      `${apiBase}/drive/v3/files/${encodeURIComponent(fileId)}` +
      `?supportsAllDrives=true&alt=media${abuse ? "&acknowledgeAbuse=true" : ""}`;

    const upstreamHeaders = {
      Authorization: `Bearer ${accessToken}`,
    };
    for (const h of ["range", "if-range", "if-none-match", "if-modified-since"]) {
      const val = req.headers[h];
      if (typeof val === "string" && val.trim()) {
        upstreamHeaders[h] = val;
      }
    }

    const abortController = new AbortController();
    req.on("close", () => {
      if (!res.writableEnded) {
        abortController.abort();
      }
    });

    let upstreamResp;
    try {
      upstreamResp = await fetch(upstreamUrl, {
        method: req.method === "HEAD" ? "HEAD" : "GET",
        headers: upstreamHeaders,
        redirect: "follow",
        signal: abortController.signal,
      });
    } catch (err) {
      if (abortController.signal.aborted) return;
      return sendJson(res, 502, { error: "upstream google drive fetch failed", detail: String(err.message || err) });
    }

    const outHeaders = {
      "Cache-Control": "private, no-store",
      "X-Robots-Tag": "noindex",
      "Access-Control-Allow-Origin": "*",
      "Access-Control-Expose-Headers": "Content-Length, Content-Range, Accept-Ranges, Content-Disposition",
    };
    for (const h of [
      "content-type",
      "content-length",
      "content-range",
      "accept-ranges",
      "etag",
      "last-modified",
    ]) {
      const val = upstreamResp.headers.get(h);
      if (val) outHeaders[h] = val;
    }
    if (!outHeaders["accept-ranges"]) {
      outHeaders["accept-ranges"] = "bytes";
    }
    const cd = buildContentDisposition(filename);
    if (cd && upstreamResp.ok) {
      outHeaders["content-disposition"] = cd;
    }

    res.writeHead(upstreamResp.status, outHeaders);
    if (req.method === "HEAD" || !upstreamResp.body) {
      res.end();
      return;
    }

    try {
      await pipeline(Readable.fromWeb(upstreamResp.body), res);
    } catch {
      // Client disconnect / stream abort is normal during media seeking
      if (!res.destroyed) res.destroy();
    }
  }

  return http.createServer(async (req, res) => {
    try {
      const url = new URL(req.url || "/", `http://${req.headers.host || "localhost"}`);

      if (req.method === "OPTIONS") {
        res.writeHead(204, {
          "Access-Control-Allow-Origin": "*",
          "Access-Control-Allow-Methods": "GET, HEAD, OPTIONS",
          "Access-Control-Allow-Headers": "Range, If-Range, If-None-Match, If-Modified-Since",
          "Access-Control-Max-Age": "86400",
        });
        res.end();
        return;
      }

      if (url.pathname === "/healthz" || url.pathname === "/") {
        return sendJson(res, 200, {
          ok: true,
          service: "hexgate-gd-edge-server",
          configured: Boolean(env.EDGE_SECRET && env.EDGE_SECRET.trim()),
          signed_id_ready: Boolean(
            (env.GD_CLIENT_ID && env.GD_CLIENT_SECRET && env.GD_REFRESH_TOKEN) ||
              env.GD_SERVICE_ACCOUNT_JSON ||
              env.GD_SERVICE_ACCOUNT_FILE,
          ),
        });
      }

      if (req.method !== "GET" && req.method !== "HEAD") {
        return sendJson(res, 405, { error: "method not allowed" });
      }

      const secret = (env.EDGE_SECRET || "").trim();
      if (!secret) {
        return sendJson(res, 500, { error: "EDGE_SECRET is not configured" });
      }

      const nowSec = Math.floor(Date.now() / 1000);
      const segments = url.pathname.split("/").filter(Boolean);

      // Mode 1: /p/<ticket>/<optional_filename> (sealed_ticket)
      if (segments[0] === "p" && segments.length >= 2) {
        const ticket = segments[1];
        const urlFilename = segments.slice(2).map(safeDecodeURIComponent).join("/");
        let payload;
        try {
          payload = openSealedTicket(secret, ticket);
        } catch (err) {
          return sendJson(res, 403, { error: "invalid or tampered ticket", detail: String(err.message || err) });
        }
        if (payload.exp < nowSec) {
          return sendJson(res, 410, { error: "ticket expired" });
        }
        const apiBase = resolveAllowedApiBase(payload.api, env);
        if (!apiBase) {
          return sendJson(res, 403, { error: "upstream api origin not allowed" });
        }
        return await proxyDriveMedia(req, res, {
          apiBase,
          fileId: payload.fid,
          accessToken: payload.tok,
          abuse: Boolean(payload.abuse),
          filename: payload.name || urlFilename,
        });
      }

      // Mode 2: /f/<file_id>/<optional_filename>?exp=&abuse=&sig= (signed_id)
      if (segments[0] === "f" && segments.length >= 2) {
        const fileId = safeDecodeURIComponent(segments[1]);
        const urlFilename = segments.slice(2).map(safeDecodeURIComponent).join("/");
        const exp = Number(url.searchParams.get("exp") || "0");
        const abuse = url.searchParams.get("abuse") === "1";
        const sig = url.searchParams.get("sig") || "";

        if (!fileId || !Number.isFinite(exp) || exp <= 0 || !sig) {
          return sendJson(res, 400, { error: "missing required query params (exp, sig)" });
        }
        if (exp < nowSec) {
          return sendJson(res, 410, { error: "signed url expired" });
        }
        if (!verifySignedFileId(secret, fileId, exp, abuse, sig)) {
          return sendJson(res, 403, { error: "invalid signature" });
        }
        const apiBase = resolveAllowedApiBase(env.GD_API_BASE || DEFAULT_GD_API_BASE, env);
        if (!apiBase) {
          return sendJson(res, 500, { error: "invalid GD_API_BASE configuration" });
        }
        let accessToken;
        try {
          accessToken = await getAccessToken();
        } catch (err) {
          return sendJson(res, 502, { error: String(err.message || err) });
        }
        return await proxyDriveMedia(req, res, {
          apiBase,
          fileId,
          accessToken,
          abuse,
          filename: urlFilename,
        });
      }

      return sendJson(res, 404, { error: "not found" });
    } catch (err) {
      if (!res.headersSent) {
        sendJson(res, 500, { error: "internal edge proxy error", detail: String(err.message || err) });
      } else if (!res.destroyed) {
        res.destroy();
      }
    }
  });
}

// Start server when executed directly
const isMain = process.argv[1] && new URL(`file://${process.argv[1]}`).href === import.meta.url;
if (isMain) {
  const host = (process.env.HOST || "0.0.0.0").trim();
  const port = Number(process.env.PORT || "8787");
  if (!process.env.EDGE_SECRET || !process.env.EDGE_SECRET.trim()) {
    console.warn("[hexgate-gd-edge] WARNING: EDGE_SECRET is not set; all /p and /f requests will return 500.");
  }
  const server = createEdgeServer(process.env);
  server.listen(port, host, () => {
    console.log(`[hexgate-gd-edge] listening on http://${host}:${port} (healthz: /healthz)`);
  });

  const shutdown = signal => {
    console.log(`[hexgate-gd-edge] received ${signal}, shutting down...`);
    server.close(() => process.exit(0));
    setTimeout(() => process.exit(0), 5000).unref();
  };
  process.on("SIGINT", () => shutdown("SIGINT"));
  process.on("SIGTERM", () => shutdown("SIGTERM"));
}
