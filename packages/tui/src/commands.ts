export interface CommandSpec {
  name: string;
  summary: string;
  usage?: string;
}

export const COMMANDS: readonly CommandSpec[] = [
  { name: "model", usage: "/model [provider] [model]", summary: "Show or switch provider / model" },
  { name: "new", summary: "Start a new session" },
  { name: "retry", summary: "Run the last turn again" },
  { name: "compact", usage: "/compact [instructions]", summary: "Compact earlier conversation history" },
  { name: "clear", summary: "Clear the active conversation branch" },
  { name: "context", summary: "Show workspace, instructions, skills, and token usage" },
  { name: "help", summary: "List slash commands and keyboard shortcuts" },
  { name: "exit", summary: "Exit Albiagent TUI (alias: /quit)" },
];

const ALIASES: Readonly<Record<string, string>> = {
  quit: "exit",
};

export interface ParsedCommand {
  name: string;
  args: string[];
  rawArgs: string;
}

/** Parses a local slash command, or returns null for ordinary messages (such as `/usr/bin/env`). */
export function parseCommand(text: string): ParsedCommand | null {
  const m = /^\/([a-z]+)(?:\s+([\s\S]*))?$/i.exec(text.trim());
  const rawName = m?.[1]?.toLowerCase();
  if (!m || !rawName) return null;
  const name = ALIASES[rawName] ?? rawName;
  if (!COMMANDS.some((c) => c.name === name)) return null;
  const rawArgs = (m[2] ?? "").trim();
  return { name, args: rawArgs ? rawArgs.split(/\s+/).filter(Boolean) : [], rawArgs };
}

export function matchCommands(query: string): CommandSpec[] {
  const q = query.toLowerCase();
  const starts = COMMANDS.filter((c) => c.name.startsWith(q));
  return [...starts, ...COMMANDS.filter((c) => !c.name.startsWith(q) && c.name.includes(q))];
}

export type ModelRequest = { show: true } | { show: false; provider: string; model?: string } | { error: string };

export function resolveModelArgs(args: string[], providers: readonly string[], current: string): ModelRequest {
  const [first, second, ...rest] = args;
  if (first === undefined) return { show: true };
  if (rest.length > 0) return { error: "Usage: /model [provider] [model]" };
  if (second !== undefined) {
    if (!providers.includes(first)) {
      return { error: `Unknown provider "${first}". Available: ${providers.join(", ")}` };
    }
    return { show: false, provider: first, model: second };
  }
  if (providers.includes(first)) return { show: false, provider: first };
  return { show: false, provider: current, model: first };
}
