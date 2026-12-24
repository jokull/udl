import { createHash } from "node:crypto";
import { mkdir, appendFile } from "node:fs/promises";
import { homedir } from "node:os";
import { dirname, resolve, sep } from "node:path";
import { spawn } from "node:child_process";

// The deployed binary, not a checkout build: a stale one would rewrite shadow
// manifests without rules the daemon knows about.
export const UDL_BIN = process.env.UDL_BIN ?? resolve(homedir(), "bin/udl");
export const UDL_CWD = process.env.UDL_CWD ?? dirname(UDL_BIN);
const AUDIT_PATH = process.env.UDL_MCP_AUDIT_PATH ?? resolve(homedir(), ".local/state/udl-mcp/audit.jsonl");
const MAX_OUTPUT_BYTES = 1024 * 1024;

export type CommandSpec = {
  operation: string;
  args: string[];
  timeoutMs?: number;
};

export type CommandResult = {
  ok: boolean;
  operation: string;
  command: string[];
  exitCode: number | null;
  signal: string | null;
  timedOut: boolean;
  durationMs: number;
  stdout: string;
  stderr: string;
};

function appendBounded(chunks: Buffer[], chunk: Buffer, currentBytes: number): number {
  if (currentBytes >= MAX_OUTPUT_BYTES) return currentBytes;
  const remaining = MAX_OUTPUT_BYTES - currentBytes;
  chunks.push(chunk.subarray(0, remaining));
  return currentBytes + Math.min(chunk.byteLength, remaining);
}

export async function runUdl(spec: CommandSpec): Promise<CommandResult> {
  const startedAt = Date.now();
  const timeoutMs = spec.timeoutMs ?? 120_000;
  const stdoutChunks: Buffer[] = [];
  const stderrChunks: Buffer[] = [];
  let stdoutBytes = 0;
  let stderrBytes = 0;
  let timedOut = false;

  return await new Promise<CommandResult>((resolveResult) => {
    const child = spawn(UDL_BIN, spec.args, {
      cwd: UDL_CWD,
      env: process.env,
      stdio: ["ignore", "pipe", "pipe"],
    });

    child.stdout.on("data", (chunk: Buffer) => {
      stdoutBytes = appendBounded(stdoutChunks, chunk, stdoutBytes);
    });
    child.stderr.on("data", (chunk: Buffer) => {
      stderrBytes = appendBounded(stderrChunks, chunk, stderrBytes);
    });

    const timeout = setTimeout(() => {
      timedOut = true;
      child.kill("SIGTERM");
      setTimeout(() => child.kill("SIGKILL"), 2_000).unref();
    }, timeoutMs);
    timeout.unref();

    child.once("error", (error) => {
      clearTimeout(timeout);
      resolveResult({
        ok: false,
        operation: spec.operation,
        command: [UDL_BIN, ...spec.args],
        exitCode: null,
        signal: null,
        timedOut,
        durationMs: Date.now() - startedAt,
        stdout: Buffer.concat(stdoutChunks).toString("utf8"),
        stderr: `${Buffer.concat(stderrChunks).toString("utf8")}\n${error.message}`.trim(),
      });
    });

    child.once("close", (code, signal) => {
      clearTimeout(timeout);
      const stdout = Buffer.concat(stdoutChunks).toString("utf8").trim();
      const stderr = Buffer.concat(stderrChunks).toString("utf8").trim();
      resolveResult({
        ok: code === 0 && !timedOut,
        operation: spec.operation,
        command: [UDL_BIN, ...spec.args],
        exitCode: code,
        signal,
        timedOut,
        durationMs: Date.now() - startedAt,
        stdout: stdoutBytes >= MAX_OUTPUT_BYTES ? `${stdout}\n[output truncated]` : stdout,
        stderr: stderrBytes >= MAX_OUTPUT_BYTES ? `${stderr}\n[output truncated]` : stderr,
      });
    });
  });
}

function redactAuditValue(key: string, value: unknown): unknown {
  if (typeof value !== "string") return value;
  if (key.toLowerCase().includes("url")) {
    try {
      const url = new URL(value);
      return `${url.origin}${url.pathname}`;
    } catch {
      return "[redacted-url]";
    }
  }
  return value.length > 300 ? `${value.slice(0, 300)}…` : value;
}

export async function auditToolCall(tool: string, input: object, result: CommandResult): Promise<void> {
  await mkdir(dirname(AUDIT_PATH), { recursive: true, mode: 0o700 });
  const redactedInput = Object.fromEntries(
    Object.entries(input).map(([key, value]) => [key, redactAuditValue(key, value)]),
  );
  const record = {
    timestamp: new Date().toISOString(),
    requestId: createHash("sha256").update(`${Date.now()}:${process.pid}:${tool}`).digest("hex").slice(0, 16),
    tool,
    input: redactedInput,
    ok: result.ok,
    exitCode: result.exitCode,
    timedOut: result.timedOut,
    durationMs: result.durationMs,
  };
  await appendFile(AUDIT_PATH, `${JSON.stringify(record)}\n`, { encoding: "utf8", mode: 0o600 });
}

export function assertDownloadPath(path: string): string {
  const base = resolve("/Volumes/Plex/downloads");
  const candidate = resolve(path);
  if (candidate !== base && !candidate.startsWith(`${base}${sep}`)) {
    throw new Error(`Import path must be inside ${base}`);
  }
  return candidate;
}
