import { execFileSync } from "node:child_process";
import { Client, StreamableHTTPClientTransport } from "@modelcontextprotocol/client";

const token = execFileSync("/usr/bin/security", [
  "find-generic-password",
  "-a", "jokull",
  "-s", "udl-mcp-token",
  "-w",
], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();

const url = new URL(process.env.UDL_MCP_SMOKE_URL ?? "http://127.0.0.1:9877/mcp");
const client = new Client({ name: "udl-mcp-smoke", version: "0.1.0" });
const transport = new StreamableHTTPClientTransport(url, {
  authProvider: { token: async () => token },
});

try {
  await client.connect(transport);
  const tools = await client.listTools();
  const status = await client.callTool({ name: "system_status", arguments: {} });
  if (status.isError === true) throw new Error("system_status returned an MCP tool error");
  console.log(JSON.stringify({ ok: true, url: url.toString(), toolCount: tools.tools.length, statusToolWorked: true }));
} finally {
  await client.close();
}
