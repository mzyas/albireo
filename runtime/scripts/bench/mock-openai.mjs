// OpenAI chat-completions mock (SSE streaming) for scripts/bench/bench.mjs. Prints its port.
//
// The requested model id picks the behaviour: `<kind>-<rounds>-<chunks>`
//   kind    bench:  tool rounds cycle read_file / grep (packages, *.ts) / list_dir
//           benchg: every tool round greps the whole workspace for a pattern that never matches
//   rounds  tool-call rounds before the final answer (counted from the tool results in the request)
//   chunks  content deltas streamed in the final answer
// GET /stats returns one entry per request (arrival and end of response, in ms); POST /reset clears it.
import http from "node:http";

const port = Number(process.argv[2] ?? 0);
const log = [];

const TOOL_CALLS = [
  { name: "read_file", args: { path: "packages/core/src/session.ts" } },
  { name: "grep", args: { pattern: "export (async )?function", path: "packages", include: "*.ts" } },
  { name: "list_dir", args: { path: "packages/core/src" } },
];
// No match anywhere, so the search never stops early at its match limit.
const FULL_SCAN_GREP = { name: "grep", args: { pattern: "albireo_bench_(nomatch|zzqq)_\\w+", path: "." } };

function sse(model, delta, finishReason = null) {
  const chunk = { id: "chatcmpl-bench", object: "chat.completion.chunk", created: 0, model };
  chunk.choices = [{ index: 0, delta, finish_reason: finishReason }];
  return `data: ${JSON.stringify(chunk)}\n\n`;
}

function respond(res, body, entry) {
  const model = String(body.model ?? "bench-0-1");
  const [kind, rounds, chunks] = /^(bench|benchg)-(\d+)-(\d+)$/.exec(model)?.slice(1) ?? ["bench", "0", "1"];
  res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
  if (entry.toolMsgs < Number(rounds)) {
    const call = kind === "benchg" ? FULL_SCAN_GREP : TOOL_CALLS[entry.toolMsgs % TOOL_CALLS.length];
    const toolCall = {
      index: 0,
      id: `call_${entry.toolMsgs}`,
      type: "function",
      function: { name: call.name, arguments: JSON.stringify(call.args) },
    };
    res.write(sse(model, { role: "assistant", content: null }));
    res.write(sse(model, { tool_calls: [toolCall] }));
    res.write(sse(model, {}, "tool_calls"));
  } else {
    res.write(sse(model, { role: "assistant", content: "" }));
    // Batched writes, so the mock is not what limits the stream.
    let buf = "";
    for (let i = 0; i < Number(chunks); i++) {
      buf += sse(model, { content: `tok${i % 10} ` });
      if (buf.length > 64 * 1024) {
        res.write(buf);
        buf = "";
      }
    }
    res.write(buf + sse(model, {}, "stop"));
  }
  const usage = { prompt_tokens: 10, completion_tokens: 10, total_tokens: 20 };
  res.write(
    `data: ${JSON.stringify({ id: "chatcmpl-bench", object: "chat.completion.chunk", choices: [], usage })}\n\n`,
  );
  res.end("data: [DONE]\n\n", () => {
    entry.finished = performance.now();
  });
}

const server = http.createServer((req, res) => {
  if (req.method === "GET" && req.url === "/stats") {
    res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify(log));
    return;
  }
  if (req.method === "POST" && req.url === "/reset") {
    log.length = 0;
    res.end("ok");
    return;
  }
  const arrived = performance.now();
  const parts = [];
  req.on("data", (d) => parts.push(d));
  req.on("end", () => {
    const raw = Buffer.concat(parts);
    let body;
    try {
      body = JSON.parse(raw.toString("utf8"));
    } catch {
      res.writeHead(400).end("bad json");
      return;
    }
    const messages = Array.isArray(body.messages) ? body.messages : [];
    const toolMsgs = messages.filter((m) => m.role === "tool").length;
    const entry = { arrived, finished: 0, bytes: raw.length, messages: messages.length, toolMsgs };
    log.push(entry);
    respond(res, body, entry);
  });
});

// Longer than any pause in a benchmark run, so the driver's own keep-alive socket is not reset.
server.keepAliveTimeout = 10 * 60_000;
server.listen(port, "127.0.0.1", () => console.log(server.address().port));
