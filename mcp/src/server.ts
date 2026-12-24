import { createHash, timingSafeEqual } from "node:crypto";
import { execFileSync } from "node:child_process";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import type { AuthInfo } from "@modelcontextprotocol/server";
import { createMcpHandler } from "@modelcontextprotocol/server";
import { hostHeaderValidation, originValidation, toNodeHandler } from "@modelcontextprotocol/node";
import { createUdlServer } from "./tools.js";

const HOST = process.env.UDL_MCP_HOST ?? "127.0.0.1";
const PORT = Number(process.env.UDL_MCP_PORT ?? "9877");
const PUBLIC_URL = process.env.UDL_MCP_PUBLIC_URL ?? `http://localhost:${PORT}/mcp`;
const PUBLIC_HOST = new URL(PUBLIC_URL).hostname;
const KEYCHAIN_SERVICE = process.env.UDL_MCP_KEYCHAIN_SERVICE ?? "udl-mcp-token";
const KEYCHAIN_ACCOUNT = process.env.UDL_MCP_KEYCHAIN_ACCOUNT ?? "jokull";
const RATE_LIMIT_PER_MINUTE = 120;

function loadAdminToken(): string {
  const fromEnvironment = process.env.UDL_MCP_TOKEN;
  if (fromEnvironment !== undefined && fromEnvironment.length >= 32) return fromEnvironment;
  const token = execFileSync("/usr/bin/security", [
    "find-generic-password",
    "-a", KEYCHAIN_ACCOUNT,
    "-s", KEYCHAIN_SERVICE,
    "-w",
  ], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();
  if (token.length < 32) throw new Error("UDL MCP admin token is missing or too short");
  return token;
}

const adminTokenHash = createHash("sha256").update(loadAdminToken()).digest();

function tokenMatches(candidate: string): boolean {
  const candidateHash = createHash("sha256").update(candidate).digest();
  return timingSafeEqual(candidateHash, adminTokenHash);
}

function bearerToken(request: IncomingMessage): string | undefined {
  const value = request.headers.authorization;
  if (typeof value !== "string") return undefined;
  const match = /^Bearer ([^\s]+)$/i.exec(value);
  return match?.[1];
}

function unauthorized(response: ServerResponse): void {
  response.writeHead(401, {
    "content-type": "application/json; charset=utf-8",
    "cache-control": "no-store",
    "www-authenticate": 'Bearer realm="udl-media-admin"',
  });
  response.end(JSON.stringify({ error: "invalid_token" }));
}

const rateBuckets = new Map<string, { minute: number; count: number }>();
function rateLimited(request: IncomingMessage): boolean {
  const forwarded = request.headers["x-forwarded-for"];
  const key = (typeof forwarded === "string" ? forwarded.split(",")[0]?.trim() : undefined) ?? request.socket.remoteAddress ?? "unknown";
  const minute = Math.floor(Date.now() / 60_000);
  const current = rateBuckets.get(key);
  if (current === undefined || current.minute !== minute) {
    rateBuckets.set(key, { minute, count: 1 });
    return false;
  }
  current.count += 1;
  return current.count > RATE_LIMIT_PER_MINUTE;
}

const validateHost = hostHeaderValidation([PUBLIC_HOST, "localhost", "127.0.0.1"]);
const validateOrigin = originValidation([PUBLIC_HOST, "muse.ai", "agent.meta.ai", "meta.ai", "localhost", "127.0.0.1"]);

const mcpHandler = createMcpHandler(() => createUdlServer(), {
  legacy: "stateless",
  onerror(error) {
    console.error(JSON.stringify({ timestamp: new Date().toISOString(), event: "mcp_error", error: error.message }));
  },
});
const nodeMcpHandler = toNodeHandler(mcpHandler, {
  maxRequestBodySize: 128 * 1024,
  onerror(error) {
    console.error(JSON.stringify({ timestamp: new Date().toISOString(), event: "adapter_error", error: error.message }));
  },
});

type AuthenticatedRequest = IncomingMessage & { auth?: AuthInfo };

const httpServer = createServer(async (request: AuthenticatedRequest, response) => {
  if (!validateHost(request, response) || !validateOrigin(request, response)) return;
  const pathname = new URL(request.url ?? "/", `http://${request.headers.host ?? "localhost"}`).pathname;

  if (pathname === "/healthz") {
    response.writeHead(200, { "content-type": "application/json; charset=utf-8", "cache-control": "no-store" });
    response.end(JSON.stringify({ ok: true, service: "udl-media-admin", version: "0.1.0" }));
    return;
  }

  if (pathname === "/") {
    response.writeHead(200, { "content-type": "application/json; charset=utf-8", "cache-control": "no-store" });
    response.end(JSON.stringify({ name: "UDL Media Admin MCP", transport: "streamable-http", endpoint: "/mcp", authentication: "bearer" }));
    return;
  }

  if (pathname !== "/mcp") {
    response.writeHead(404, { "content-type": "application/json; charset=utf-8" });
    response.end(JSON.stringify({ error: "not_found" }));
    return;
  }

  if (rateLimited(request)) {
    response.writeHead(429, { "content-type": "application/json; charset=utf-8", "retry-after": "60", "cache-control": "no-store" });
    response.end(JSON.stringify({ error: "rate_limited" }));
    return;
  }

  const token = bearerToken(request);
  if (token === undefined || !tokenMatches(token)) {
    const authorization = request.headers.authorization;
    const scheme = typeof authorization === "string"
      ? authorization.split(/\s+/, 1)[0]?.toLowerCase() ?? "unknown"
      : "missing";
    console.warn(JSON.stringify({
      timestamp: new Date().toISOString(),
      event: "auth_rejected",
      method: request.method,
      userAgent: request.headers["user-agent"] ?? "unknown",
      authorizationPresent: typeof authorization === "string",
      authorizationScheme: scheme,
      xApiKeyPresent: typeof request.headers["x-api-key"] === "string",
    }));
    unauthorized(response);
    return;
  }

  request.auth = {
    token: "[redacted]",
    clientId: "muse-admin",
    scopes: ["media:admin"],
    expiresAt: Math.floor(Date.now() / 1000) + 10 * 365 * 24 * 60 * 60,
    resource: new URL(PUBLIC_URL),
  };
  if (request.method === undefined || request.url === undefined) {
    response.writeHead(400, { "content-type": "application/json; charset=utf-8" });
    response.end(JSON.stringify({ error: "invalid_request" }));
    return;
  }
  const adapterRequest = request as AuthenticatedRequest & { method: string; url: string };
  await nodeMcpHandler(adapterRequest, response);
});

httpServer.listen(PORT, HOST, () => {
  console.log(JSON.stringify({ timestamp: new Date().toISOString(), event: "listening", host: HOST, port: PORT, publicUrl: PUBLIC_URL }));
});

for (const signal of ["SIGINT", "SIGTERM"] as const) {
  process.on(signal, () => {
    httpServer.close(() => process.exit(0));
    setTimeout(() => process.exit(1), 5_000).unref();
  });
}
