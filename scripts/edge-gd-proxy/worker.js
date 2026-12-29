/**
 * Hexgate Google Drive Edge 302 Proxy — Cloudflare Worker
 *
 * Zero-dependency single-file Cloudflare Worker implementing Hexgate's `edge_302` wire contract:
 *   1. `sealed_ticket`: GET|HEAD /p/<base64url_ticket>/<optional_filename>
 *      - Stateless mode: Worker ONLY needs `EDGE_SECRET` (AES-256-GCM key derived via
 *        SHA-256("hexgate-gd-edge-v1:" + EDGE_SECRET)).
 *   2. `signed_id`:     GET|HEAD /f/<file_id>/<optional_filename>?exp=<unix>&abuse=<0|1>&sig=<hex>
 *      - Stateful-credential mode: Worker verifies HMAC-SHA256("v1:<fid>:<exp>:<0|1>") with
 *        `EDGE_SECRET` and refreshes its own Google OAuth2 access token using
 *        `GD_CLIENT_ID`, `GD_CLIENT_SECRET`, `GD_REFRESH_TOKEN` (cached in isolate memory).
 *   3. Health check:    GET /healthz
 *
 * Environment bindings (wrangler secret put / Dashboard Variables & Secrets):
 *   - EDGE_SECRET          (required) Must match Hexgate's `edge_proxy_secret`
 *   - ALLOWED_API_ORIGINS  (optional) Comma-separated extra allowed upstream origins
 *                                     (default: https://www.googleapis.com)
 *   - GD_API_BASE          (optional) Default upstream base for `signed_id` mode
 *                                     (default: https://www.googleapis.com)
 *   - GD_CLIENT_ID         (optional, signed_id mode)
 *   - GD_CLIENT_SECRET     (optional, signed_id mode)
 *   - GD_REFRESH_TOKEN     (optional, signed_id mode)
 *   - GD_OAUTH_TOKEN_URL   (optional, default: https://oauth2.googleapis.com/token)
 */

const KEY_PREFIX = "hexgate-gd-edge-v1:";
const DEFAULT_GD_API_BASE = "https://www.googleapis.com";
const DEFAULT_GD_TOKEN_URL = "https://oauth2.googleapis.com/token";
const encoder = new TextEncoder();
const decoder = new TextDecoder();

// Isolate-local caches (safe across requests in the same Worker isolate)
let cachedAesSecret = "";
let cachedAesKey = null;
let cachedHmacSecret = "";
let cachedHmacKey = null;
let cachedOAuthToken = { accessToken: "", expiresAtMs: 0 };

function base64UrlDecode(input) {
  const clean = input.trim().replace(/-/g, "+").replace(/_/g, "/");
  const pad = clean.length % 4 === 0 ? "" : "=".repeat(4 - (clean.length % 4));
  const binary = atob(clean + pad);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    bytes[i] = binary.charCodeAt(i);
  }
  return bytes;
}

function hexToBytes(hex) {
  const clean = hex.trim().toLowerCase();
  if (clean.length === 0 || clean.length % 2 !== 0 || !/^[0-9a-f]+$/.test(clean)) {
    return null;
  }
  const out = new Uint8Array(clean.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

async function getAesKey(secret) {
  const trimmed = secret.trim();
  if (cachedAesKey && cachedAesSecret === trimmed) {
    return cachedAesKey;
  }
  const digest = await crypto.subtle.digest("SHA-256", encoder.encode(KEY_PREFIX + trimmed));
  cachedAesKey = await crypto.subtle.importKey("raw", digest, { name: "AES-GCM" }, false, [
    "decrypt",
  ]);
  cachedAesSecret = trimmed;
  return cachedAesKey;
}

async function getHmacKey(secret) {
  const trimmed = secret.trim();
  if (cachedHmacKey && cachedHmacSecret === trimmed) {
    return cachedHmacKey;
  }
  cachedHmacKey = await crypto.subtle.importKey(
    "raw",
    encoder.encode(trimmed),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["verify"],
  );
  cachedHmacSecret = trimmed;
  return cachedHmacKey;
}

async function openSealedTicket(secret, ticket) {
  const raw = base64UrlDecode(ticket);
  if (raw.length < 12 + 16) {
    throw new Error("ticket too short");
  }
  const iv = raw.subarray(0, 12);
  const ciphertext = raw.subarray(12);
  const key = await getAesKey(secret);
  const plaintext = await crypto.subtle.decrypt({ name: "AES-GCM", iv }, key, ciphertext);
  const payload = JSON.parse(decoder.decode(plaintext));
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

async function verifySignedFileId(secret, fileId, exp, abuse, sigHex) {
  const sigBytes = hexToBytes(sigHex);
  if (!sigBytes) return false;
  const key = await getHmacKey(secret);
  const msg = `v1:${fileId}:${exp}:${abuse ? "1" : "0"}`;
  return crypto.subtle.verify("HMAC", key, sigBytes, encoder.encode(msg));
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
      // ignore invalid env value
    }
  }
  if (env.ALLOWED_API_ORIGINS) {
    for (const item of env.ALLOWED_API_ORIGINS.split(",")) {
      const s = item.trim();
      if (!s) continue;
      try {
        allowed.add(new URL(s).origin);
      } catch {
        // ignore invalid origin
      }
    }
  }
  if (!allowed.has(parsed.origin)) {
    return null;
  }
  return `${parsed.origin}${parsed.pathname.replace(/\/+$/, "")}`;
}

async function getWorkerGoogleAccessToken(env) {
  const now = Date.now();
  if (cachedOAuthToken.accessToken && cachedOAuthToken.expiresAtMs - 60_000 > now) {
    return cachedOAuthToken.accessToken;
  }
  const clientId = (env.GD_CLIENT_ID || "").trim();
  const clientSecret = (env.GD_CLIENT_SECRET || "").trim();
  const refreshToken = (env.GD_REFRESH_TOKEN || "").trim();
  if (!clientId || !clientSecret || !refreshToken) {
    throw new Error(
      "signed_id mode requires GD_CLIENT_ID, GD_CLIENT_SECRET, and GD_REFRESH_TOKEN env vars",
    );
  }
  const tokenUrl = (env.GD_OAUTH_TOKEN_URL || DEFAULT_GD_TOKEN_URL).trim();
  const body = new URLSearchParams({
    client_id: clientId,
    client_secret: clientSecret,
    refresh_token: refreshToken,
    grant_type: "refresh_token",
  });
  const resp = await fetch(tokenUrl, {
    method: "POST",
    headers: { "Content-Type": "application/x-www-form-urlencoded" },
    body: body.toString(),
  });
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok || !data.access_token) {
    const detail = data.error_description || data.error || `HTTP ${resp.status}`;
    throw new Error(`Google OAuth token refresh failed: ${detail}`);
  }
  const expiresInSec = Number(data.expires_in) || 3500;
  cachedOAuthToken = {
    accessToken: String(data.access_token),
    expiresAtMs: now + expiresInSec * 1000,
  };
  return cachedOAuthToken.accessToken;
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

function jsonResponse(status, obj) {
  return new Response(JSON.stringify(obj), {
    status,
    headers: {
      "Content-Type": "application/json; charset=utf-8",
      "Cache-Control": "no-store",
      "X-Robots-Tag": "noindex",
    },
  });
}

async function proxyDriveMedia(request, { apiBase, fileId, accessToken, abuse, filename }) {
  const upstreamUrl =
    `${apiBase}/drive/v3/files/${encodeURIComponent(fileId)}` +
    `?supportsAllDrives=true&alt=media${abuse ? "&acknowledgeAbuse=true" : ""}`;

  const upstreamHeaders = new Headers();
  upstreamHeaders.set("Authorization", `Bearer ${accessToken}`);
  for (const h of ["range", "if-range", "if-none-match", "if-modified-since"]) {
    const val = request.headers.get(h);
    if (val) upstreamHeaders.set(h, val);
  }

  const upstreamResp = await fetch(upstreamUrl, {
    method: request.method === "HEAD" ? "HEAD" : "GET",
    headers: upstreamHeaders,
    redirect: "follow",
  });

  const outHeaders = new Headers();
  for (const h of [
    "content-type",
    "content-length",
    "content-range",
    "accept-ranges",
    "etag",
    "last-modified",
  ]) {
    const val = upstreamResp.headers.get(h);
    if (val) outHeaders.set(h, val);
  }
  if (!outHeaders.has("accept-ranges")) {
    outHeaders.set("accept-ranges", "bytes");
  }
  const cd = buildContentDisposition(filename);
  if (cd && upstreamResp.ok) {
    outHeaders.set("content-disposition", cd);
  }
  outHeaders.set("cache-control", "private, no-store");
  outHeaders.set("x-robots-tag", "noindex");
  outHeaders.set("access-control-allow-origin", "*");
  outHeaders.set(
    "access-control-expose-headers",
    "Content-Length, Content-Range, Accept-Ranges, Content-Disposition",
  );

  return new Response(request.method === "HEAD" ? null : upstreamResp.body, {
    status: upstreamResp.status,
    statusText: upstreamResp.statusText,
    headers: outHeaders,
  });
}

function safeDecodeURIComponent(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

export default {
  async fetch(request, env) {
    const url = new URL(request.url);

    if (request.method === "OPTIONS") {
      return new Response(null, {
        status: 204,
        headers: {
          "Access-Control-Allow-Origin": "*",
          "Access-Control-Allow-Methods": "GET, HEAD, OPTIONS",
          "Access-Control-Allow-Headers": "Range, If-Range, If-None-Match, If-Modified-Since",
          "Access-Control-Max-Age": "86400",
        },
      });
    }

    if (url.pathname === "/healthz" || url.pathname === "/") {
      return jsonResponse(200, {
        ok: true,
        service: "hexgate-gd-edge-worker",
        configured: Boolean(env.EDGE_SECRET && env.EDGE_SECRET.trim()),
        signed_id_ready: Boolean(env.GD_CLIENT_ID && env.GD_CLIENT_SECRET && env.GD_REFRESH_TOKEN),
      });
    }

    if (request.method !== "GET" && request.method !== "HEAD") {
      return jsonResponse(405, { error: "method not allowed" });
    }

    const secret = (env.EDGE_SECRET || "").trim();
    if (!secret) {
      return jsonResponse(500, { error: "EDGE_SECRET is not configured on this Worker" });
    }

    const nowSec = Math.floor(Date.now() / 1000);
    const segments = url.pathname.split("/").filter(Boolean);

    // Mode 1: /p/<ticket>/<optional_filename> (sealed_ticket — stateless)
    if (segments[0] === "p" && segments.length >= 2) {
      const ticket = segments[1];
      const urlFilename = segments.slice(2).map(safeDecodeURIComponent).join("/");
      let payload;
      try {
        payload = await openSealedTicket(secret, ticket);
      } catch (err) {
        return jsonResponse(403, { error: "invalid or tampered ticket", detail: String(err.message || err) });
      }
      if (payload.exp < nowSec) {
        return jsonResponse(410, { error: "ticket expired" });
      }
      const apiBase = resolveAllowedApiBase(payload.api, env);
      if (!apiBase) {
        return jsonResponse(403, { error: "upstream api origin not allowed" });
      }
      return proxyDriveMedia(request, {
        apiBase,
        fileId: payload.fid,
        accessToken: payload.tok,
        abuse: Boolean(payload.abuse),
        filename: payload.name || urlFilename,
      });
    }

    // Mode 2: /f/<file_id>/<optional_filename>?exp=<unix>&abuse=<0|1>&sig=<hex> (signed_id)
    if (segments[0] === "f" && segments.length >= 2) {
      const fileId = safeDecodeURIComponent(segments[1]);
      const urlFilename = segments.slice(2).map(safeDecodeURIComponent).join("/");
      const exp = Number(url.searchParams.get("exp") || "0");
      const abuse = url.searchParams.get("abuse") === "1";
      const sig = url.searchParams.get("sig") || "";

      if (!fileId || !Number.isFinite(exp) || exp <= 0 || !sig) {
        return jsonResponse(400, { error: "missing required query params (exp, sig)" });
      }
      if (exp < nowSec) {
        return jsonResponse(410, { error: "signed url expired" });
      }
      const valid = await verifySignedFileId(secret, fileId, exp, abuse, sig);
      if (!valid) {
        return jsonResponse(403, { error: "invalid signature" });
      }
      const apiBase = resolveAllowedApiBase(env.GD_API_BASE || DEFAULT_GD_API_BASE, env);
      if (!apiBase) {
        return jsonResponse(500, { error: "invalid GD_API_BASE configuration" });
      }
      let accessToken;
      try {
        accessToken = await getWorkerGoogleAccessToken(env);
      } catch (err) {
        return jsonResponse(502, { error: String(err.message || err) });
      }
      return proxyDriveMedia(request, {
        apiBase,
        fileId,
        accessToken,
        abuse,
        filename: urlFilename,
      });
    }

    return jsonResponse(404, { error: "not found" });
  },
};
