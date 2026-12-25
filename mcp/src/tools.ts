import { McpServer, type ToolAnnotations } from "@modelcontextprotocol/server";
import * as z from "zod";
import { assertDownloadPath, auditToolCall, runUdl, type CommandResult, type CommandSpec } from "./runner.js";

const Identifier = z.union([z.number().int().positive(), z.string().min(1).max(200)]);
const MediaType = z.enum(["movie", "tv"]);
const QueueTarget = z.string().regex(/^(movie:\d+|episode:\d+:S\d{2}E\d{2})$/);

const CommandResultSchema = z.object({
  ok: z.boolean(),
  operation: z.string(),
  command: z.array(z.string()),
  exitCode: z.number().int().nullable(),
  signal: z.string().nullable(),
  timedOut: z.boolean(),
  durationMs: z.number().int().nonnegative(),
  stdout: z.string(),
  stderr: z.string(),
});

const readOnly: ToolAnnotations = {
  readOnlyHint: true,
  destructiveHint: false,
  idempotentHint: true,
  openWorldHint: false,
};
const mutating: ToolAnnotations = {
  readOnlyHint: false,
  destructiveHint: false,
  idempotentHint: false,
  openWorldHint: false,
};
const destructive: ToolAnnotations = {
  readOnlyHint: false,
  destructiveHint: true,
  idempotentHint: false,
  openWorldHint: false,
};

function textFor(result: CommandResult): string {
  if (result.ok) return result.stdout || `${result.operation}: completed successfully`;
  const detail = result.stderr || result.stdout || "No command output";
  return `${result.operation}: failed${result.timedOut ? " (timed out)" : ""}\n${detail}`;
}

async function execute(tool: string, input: object, spec: CommandSpec) {
  const result = await runUdl(spec);
  await auditToolCall(tool, input, result);
  return {
    content: [{ type: "text" as const, text: textFor(result) }],
    structuredContent: result,
    isError: !result.ok,
  };
}

function id(value: string | number): string {
  return String(value);
}

export function createUdlServer(): McpServer {
  const server = new McpServer(
    { name: "udl-media-admin", version: "0.1.0" },
    { instructions: "Private administrator tools for Jökull's UDL, Plex and shadow-media stack. Destructive tools execute immediately. Inspect current state before broad deletion or queue clearing." },
  );

  server.registerTool("system_status", {
    title: "UDL system status",
    description: "Show daemon, queue, provider, indexer, library and disk health.",
    inputSchema: z.object({}).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => execute("system_status", input, { operation: "status", args: ["status"] }));

  server.registerTool("media_search", {
    title: "Search TMDB",
    description: "Search TMDB for a movie or TV series and return IDs suitable for media_add.",
    inputSchema: z.object({ type: MediaType, query: z.string().min(1).max(200) }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => execute("media_search", input, { operation: `${input.type}.search`, args: [input.type, "search", input.query] }));

  server.registerTool("media_info", {
    title: "Media details",
    description: "Show status, files, IDs, episode/download state, history and blocklist for one movie or series.",
    inputSchema: z.object({ type: MediaType, identifier: Identifier }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => execute("media_info", input, { operation: `${input.type}.info`, args: [input.type, "info", id(input.identifier)] }));

  server.registerTool("media_list", {
    title: "List media",
    description: "List tracked movies or monitored TV series.",
    inputSchema: z.object({ type: MediaType }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => execute("media_list", input, { operation: `${input.type}.list`, args: [input.type, "list"] }));

  server.registerTool("media_add", {
    title: "Add media",
    description: "Add and monitor a movie or TV series by exact TMDB ID. UDL may immediately search and download it.",
    inputSchema: z.object({ type: MediaType, tmdbId: z.number().int().positive() }).strict(),
    outputSchema: CommandResultSchema,
    annotations: mutating,
  }, async (input) => execute("media_add", input, { operation: `${input.type}.add`, args: [input.type, "add", String(input.tmdbId)], timeoutMs: 300_000 }));

  server.registerTool("media_remove", {
    title: "Remove media",
    description: "Remove a movie or TV series from UDL. Movie removal deletes files unless keepFiles is true; TV removal stops monitoring and keeps files.",
    inputSchema: z.object({ type: MediaType, identifier: Identifier, keepFiles: z.boolean().default(false) }).strict(),
    outputSchema: CommandResultSchema,
    annotations: destructive,
  }, async (input) => {
    const args = [input.type, "remove", id(input.identifier)];
    if (input.type === "movie" && input.keepFiles) args.push("--keep-files");
    return execute("media_remove", input, { operation: `${input.type}.remove`, args });
  });

  server.registerTool("media_delete_files", {
    title: "Delete media files",
    description: "Delete local files and reset media to wanted. For TV, omit season/episode to delete the whole series. Can blocklist the old release and immediately re-search.",
    inputSchema: z.object({
      type: MediaType,
      identifier: Identifier,
      season: z.number().int().nonnegative().optional(),
      episode: z.number().int().positive().optional(),
      searchAgain: z.boolean().default(false),
    }).strict().superRefine((value, context) => {
      if (value.type === "movie" && (value.season !== undefined || value.episode !== undefined)) context.addIssue({ code: "custom", message: "season/episode are TV-only" });
      if (value.episode !== undefined && value.season === undefined) context.addIssue({ code: "custom", message: "episode requires season" });
    }),
    outputSchema: CommandResultSchema,
    annotations: destructive,
  }, async (input) => {
    const args = [input.type, "delete", id(input.identifier), "--execute"];
    if (input.season !== undefined) args.push("--season", String(input.season));
    if (input.episode !== undefined) args.push("--episode", String(input.episode));
    if (input.searchAgain) args.push("--search");
    return execute("media_delete_files", input, { operation: `${input.type}.delete`, args, timeoutMs: 300_000 });
  });

  server.registerTool("tv_monitor", {
    title: "Change TV monitoring",
    description: "Show or change monitored seasons for a series: all, latest, none, one season on, or one season off.",
    inputSchema: z.object({
      identifier: Identifier,
      mode: z.enum(["show", "all", "latest", "none", "season_on", "season_off"]),
      season: z.number().int().nonnegative().optional(),
    }).strict().superRefine((value, context) => {
      if ((value.mode === "season_on" || value.mode === "season_off") && value.season === undefined) context.addIssue({ code: "custom", message: "season is required for season_on/season_off" });
    }),
    outputSchema: CommandResultSchema,
    annotations: mutating,
  }, async (input) => {
    const args = ["tv", "monitor", id(input.identifier)];
    if (input.mode === "all") args.push("--all");
    if (input.mode === "latest") args.push("--latest");
    if (input.mode === "none") args.push("--none");
    if (input.mode === "season_on") args.push("--season", String(input.season));
    if (input.mode === "season_off") args.push("--season", String(input.season), "--off");
    return execute("tv_monitor", input, { operation: "tv.monitor", args });
  });

  server.registerTool("tv_profile", {
    title: "TV quality profile",
    description: "Show or override the quality profile of a series, one season, or one episode. The most specific override wins. 'default' removes the override at that level. '4k' settles for 1080p; '4k-only' waits for 4K. Downloaded episodes are kept.",
    inputSchema: z.object({
      identifier: Identifier,
      profile: z.enum(["720p", "1080p", "4k", "4k-only", "remux", "default"]).optional().describe("Omit to show the current overrides"),
      season: z.number().int().nonnegative().optional(),
      episode: z.number().int().nonnegative().optional(),
    }).strict().superRefine((value, context) => {
      if (value.episode !== undefined && value.season === undefined) context.addIssue({ code: "custom", message: "episode needs a season" });
      if (value.season !== undefined && value.profile === undefined) context.addIssue({ code: "custom", message: "season and episode need a profile to set" });
    }),
    outputSchema: CommandResultSchema,
    annotations: mutating,
  }, async (input) => {
    const args = ["tv", "profile", id(input.identifier)];
    if (input.profile !== undefined) args.push(input.profile);
    if (input.season !== undefined) args.push("--season", String(input.season));
    if (input.episode !== undefined) args.push("--episode", String(input.episode));
    return execute("tv_profile", input, { operation: "tv.profile", args });
  });

  server.registerTool("tv_episodes", {
    title: "List TV episodes",
    description: "List all episodes or one season, including wanted/downloaded state.",
    inputSchema: z.object({ identifier: Identifier, season: z.number().int().nonnegative().optional() }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => {
    const args = ["tv", "episodes", id(input.identifier)];
    if (input.season !== undefined) args.push("--season", String(input.season));
    return execute("tv_episodes", input, { operation: "tv.episodes", args });
  });

  server.registerTool("release_search", {
    title: "Search releases",
    description: "Search configured Usenet indexers and return numbered releases for a movie or one TV episode.",
    inputSchema: z.object({
      type: MediaType,
      identifier: Identifier,
      season: z.number().int().nonnegative().optional(),
      episode: z.number().int().positive().optional(),
    }).strict().superRefine((value, context) => {
      if (value.type === "tv" && (value.season === undefined || value.episode === undefined)) context.addIssue({ code: "custom", message: "TV release search requires season and episode" });
    }),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => {
    const args = [input.type, "releases", id(input.identifier)];
    if (input.type === "tv") args.push("--season", String(input.season), "--episode", String(input.episode));
    return execute("release_search", input, { operation: `${input.type}.releases`, args, timeoutMs: 180_000 });
  });

  server.registerTool("release_grab", {
    title: "Grab release",
    description: "Grab a numbered release returned by release_search for a movie or TV episode.",
    inputSchema: z.object({
      type: MediaType,
      identifier: Identifier,
      releaseNumber: z.number().int().positive(),
      season: z.number().int().nonnegative().optional(),
      episode: z.number().int().positive().optional(),
    }).strict().superRefine((value, context) => {
      if (value.type === "tv" && (value.season === undefined || value.episode === undefined)) context.addIssue({ code: "custom", message: "TV release grab requires season and episode" });
    }),
    outputSchema: CommandResultSchema,
    annotations: mutating,
  }, async (input) => {
    const args = [input.type, "grab", id(input.identifier), String(input.releaseNumber)];
    if (input.type === "tv") args.push("--season", String(input.season), "--episode", String(input.episode));
    return execute("release_grab", input, { operation: `${input.type}.grab`, args, timeoutMs: 300_000 });
  });

  server.registerTool("wanted_list", {
    title: "List wanted media",
    description: "Show all wanted movies and episodes with search timestamps and attempts.",
    inputSchema: z.object({}).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => execute("wanted_list", input, { operation: "wanted", args: ["wanted"] }));

  server.registerTool("search_trigger", {
    title: "Trigger media search",
    description: "Force an immediate search for all wanted items, one TMDB ID, one episode, or a title.",
    inputSchema: z.object({
      tmdbId: z.number().int().positive().optional(),
      title: z.string().min(1).max(200).optional(),
      season: z.number().int().nonnegative().optional(),
      episode: z.number().int().positive().optional(),
    }).strict().superRefine((value, context) => {
      if (value.tmdbId !== undefined && value.title !== undefined) context.addIssue({ code: "custom", message: "Use tmdbId or title, not both" });
      if ((value.season !== undefined || value.episode !== undefined) && value.tmdbId === undefined) context.addIssue({ code: "custom", message: "season/episode require tmdbId" });
    }),
    outputSchema: CommandResultSchema,
    annotations: mutating,
  }, async (input) => {
    const args = ["search-trigger"];
    if (input.tmdbId !== undefined) args.push("--tmdb", String(input.tmdbId));
    if (input.title !== undefined) args.push(input.title);
    if (input.season !== undefined) args.push("--season", String(input.season));
    if (input.episode !== undefined) args.push("--episode", String(input.episode));
    return execute("search_trigger", input, { operation: "search-trigger", args, timeoutMs: 600_000 });
  });

  server.registerTool("queue_manage", {
    title: "Manage download queue",
    description: "List, pause, resume, retry, evict, or clear the UDL download queue. clear_all is destructive; clear_unmonitored removes only unmonitored episode jobs.",
    inputSchema: z.object({
      action: z.enum(["list", "pause", "resume", "retry", "evict", "clear_all", "clear_unmonitored"]),
      target: QueueTarget.optional(),
    }).strict().superRefine((value, context) => {
      if (value.action === "evict" && value.target === undefined) context.addIssue({ code: "custom", message: "evict requires target" });
    }),
    outputSchema: CommandResultSchema,
    annotations: destructive,
  }, async (input) => {
    const args = ["queue"];
    if (input.action === "pause" || input.action === "resume") args.push(input.action);
    if (input.action === "retry") {
      args.push("retry");
      if (input.target !== undefined) args.push(input.target);
    }
    if (input.action === "evict") args.push("evict", String(input.target));
    if (input.action === "clear_all") args.push("clear");
    if (input.action === "clear_unmonitored") args.push("clear", "--unmonitored");
    return execute("queue_manage", input, { operation: `queue.${input.action}`, args, timeoutMs: 180_000 });
  });

  server.registerTool("history_list", {
    title: "Download history",
    description: "List download history, optionally filtered by media, event and episode.",
    inputSchema: z.object({
      limit: z.number().int().min(1).max(500).default(50),
      type: z.enum(["movie", "episode"]).optional(),
      event: z.enum(["grabbed", "completed", "failed"]).optional(),
      tmdbId: z.number().int().positive().optional(),
      season: z.number().int().nonnegative().optional(),
      episode: z.number().int().positive().optional(),
    }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => {
    const args = ["history", "--limit", String(input.limit)];
    if (input.type !== undefined) args.push("--type", input.type);
    if (input.event !== undefined) args.push("--event", input.event);
    if (input.tmdbId !== undefined) args.push("--tmdb", String(input.tmdbId));
    if (input.season !== undefined) args.push("--season", String(input.season));
    if (input.episode !== undefined) args.push("--episode", String(input.episode));
    return execute("history_list", input, { operation: "history", args });
  });

  server.registerTool("blocklist_manage", {
    title: "Manage release blocklist",
    description: "List, remove one entry, or clear the entire release blocklist.",
    inputSchema: z.object({ action: z.enum(["list", "remove", "clear"]), entryId: z.number().int().positive().optional() }).strict().superRefine((value, context) => {
      if (value.action === "remove" && value.entryId === undefined) context.addIssue({ code: "custom", message: "remove requires entryId" });
    }),
    outputSchema: CommandResultSchema,
    annotations: destructive,
  }, async (input) => {
    const args = ["blocklist"];
    if (input.action === "remove") args.push("remove", String(input.entryId));
    if (input.action === "clear") args.push("clear");
    return execute("blocklist_manage", input, { operation: `blocklist.${input.action}`, args });
  });

  server.registerTool("schedule", {
    title: "Upcoming TV schedule",
    description: "Show upcoming monitored TV episodes and their current status.",
    inputSchema: z.object({ days: z.number().int().min(1).max(365).default(30) }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => execute("schedule", input, { operation: "schedule", args: ["schedule", "--days", String(input.days)] }));

  server.registerTool("library_manage", {
    title: "Manage media library",
    description: "Verify/fix consistency, clean up names/orphans, prune unmonitored episodes or incomplete downloads, or import from /Volumes/Plex/downloads. Destructive actions execute immediately when execute=true.",
    inputSchema: z.object({
      action: z.enum(["verify", "verify_fix", "cleanup_preview", "cleanup_rename", "cleanup_delete_orphans", "prune_preview", "prune_unmonitored", "prune_incomplete_preview", "prune_incomplete", "import_preview", "import"]),
      path: z.string().min(1).max(1000).optional(),
    }).strict().superRefine((value, context) => {
      if ((value.action === "import" || value.action === "import_preview") && value.path === undefined) context.addIssue({ code: "custom", message: "import requires path" });
    }),
    outputSchema: CommandResultSchema,
    annotations: destructive,
  }, async (input) => {
    let args: string[];
    switch (input.action) {
      case "verify": args = ["library", "verify"]; break;
      case "verify_fix": args = ["library", "verify", "--fix"]; break;
      case "cleanup_preview": args = ["library", "cleanup"]; break;
      case "cleanup_rename": args = ["library", "cleanup", "--rename", "--execute"]; break;
      case "cleanup_delete_orphans": args = ["library", "cleanup", "--delete", "--execute"]; break;
      case "prune_preview": args = ["library", "prune"]; break;
      case "prune_unmonitored": args = ["library", "prune", "--unmonitored", "--execute"]; break;
      case "prune_incomplete_preview": args = ["library", "prune-incomplete"]; break;
      case "prune_incomplete": args = ["library", "prune-incomplete", "--execute"]; break;
      case "import_preview": args = ["library", "import", assertDownloadPath(String(input.path))]; break;
      case "import": args = ["library", "import", assertDownloadPath(String(input.path)), "--execute"]; break;
    }
    return execute("library_manage", input, { operation: `library.${input.action}`, args, timeoutMs: 600_000 });
  });

  server.registerTool("plex_friends", {
    title: "Inspect Plex libraries",
    description: "List shared Plex servers, check media availability on friends, or map library sections and optional counts.",
    inputSchema: z.object({
      action: z.enum(["servers", "check", "libraries"]),
      tmdbId: z.number().int().positive().optional(),
      season: z.number().int().nonnegative().optional(),
      episode: z.number().int().positive().optional(),
      counts: z.boolean().default(false),
      server: z.string().min(1).max(200).optional(),
    }).strict().superRefine((value, context) => {
      if (value.action === "check" && value.tmdbId === undefined) context.addIssue({ code: "custom", message: "check requires tmdbId" });
    }),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => {
    const args = ["plex", input.action];
    if (input.action === "check") {
      args.push(String(input.tmdbId));
      if (input.season !== undefined) args.push("--season", String(input.season));
      if (input.episode !== undefined) args.push("--episode", String(input.episode));
    }
    if (input.action === "libraries") {
      if (input.counts) args.push("--counts");
      if (input.server !== undefined) args.push("--server", input.server);
    }
    return execute("plex_friends", input, { operation: `plex.${input.action}`, args, timeoutMs: 300_000 });
  });

  server.registerTool("plex_cleanup", {
    title: "Plex cleanup",
    description: "Report old unwatched local media using Plex watch history. Read-only: delete with media_delete_files.",
    inputSchema: z.object({ days: z.number().int().min(1).max(3650).default(90), verbose: z.boolean().default(false) }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => {
    const args = ["plex", "cleanup", "--days", String(input.days)];
    if (input.verbose) args.push("--verbose");
    return execute("plex_cleanup", input, { operation: "plex.cleanup", args, timeoutMs: 600_000 });
  });

  server.registerTool("shadow_manage", {
    title: "Manage shadow libraries",
    description: "List shadows, inspect available sources, rebuild manifests, or mount/unmount an existing shadow. Mount may require configured passwordless sudo.",
    inputSchema: z.object({
      action: z.enum(["list", "sources", "manifest", "mount", "unmount"]),
      shadow: z.string().regex(/^[a-zA-Z0-9_-]{1,64}$/).optional(),
      json: z.boolean().default(false),
      cacheSizeGiB: z.number().int().min(1).max(500).default(50),
    }).strict().superRefine((value, context) => {
      if (value.action !== "list" && value.shadow === undefined) context.addIssue({ code: "custom", message: `${value.action} requires shadow` });
    }),
    outputSchema: CommandResultSchema,
    annotations: destructive,
  }, async (input) => {
    const args = ["shadow", input.action];
    if (input.shadow !== undefined) args.push(input.shadow);
    if (input.action === "manifest" && input.json) args.push("--json");
    if (input.action === "mount") args.push("--cache-size", String(input.cacheSizeGiB));
    return execute("shadow_manage", input, { operation: `shadow.${input.action}`, args, timeoutMs: 600_000 });
  });

  server.registerTool("nzb_search", {
    title: "Raw NZB search",
    description: "Search configured indexers directly for raw NZBs, bypassing the media library pipeline.",
    inputSchema: z.object({ query: z.string().min(1).max(300), category: z.string().regex(/^\d{4}$/).optional() }).strict(),
    outputSchema: CommandResultSchema,
    annotations: readOnly,
  }, async (input) => {
    const args = ["nzb", "search", input.query];
    if (input.category !== undefined) args.push("--cat", input.category);
    return execute("nzb_search", input, { operation: "nzb.search", args, timeoutMs: 180_000 });
  });

  server.registerTool("nzb_grab", {
    title: "Raw NZB grab",
    description: "Download and post-process a direct NZB URL into a fixed manual-download directory under /Volumes/Plex/downloads.",
    inputSchema: z.object({ nzbUrl: z.string().url().max(4000) }).strict(),
    outputSchema: CommandResultSchema,
    annotations: mutating,
  }, async (input) => execute("nzb_grab", input, {
    operation: "nzb.grab",
    args: ["nzb", "grab", input.nzbUrl, "--output", "/Volumes/Plex/downloads/nzb-manual"],
    timeoutMs: 3_600_000,
  }));

  return server;
}
