import assert from "node:assert/strict";
import test from "node:test";
import {
  BSU,
  createStyle,
  ESU,
  formatApprovalBanner,
  formatLiveItems,
  formatQueuesStrip,
  graphemeWidth,
  MemoryTerminalIO,
  renderMarkdown,
  ScreenRenderer,
  sanitizeInlineText,
  sanitizeTerminalText,
  stripSgr,
  toolSummary,
  truncateWidth,
  visibleWidth,
  wrapStyledLine,
} from "../dist/index.js";

test("sanitizeTerminalText strips OSC 52, CSI, DCS, ESC, and C0/C1 controls while preserving UTF-8 and LF", () => {
  const malicious = "hello\x1b]52;c;c2VjcmV0\x07 \x1b[2J\x1b[Hworld\x1bPfoo\x1b\\\x9b31m\x00\x08\r\n中文\tok";
  const clean = sanitizeTerminalText(malicious);
  assert.equal(clean, "hello world\n中文  ok");
});

test("graphemeWidth and visibleWidth handle ASCII, CJK, combining marks, and Emoji ZWJ", () => {
  assert.equal(graphemeWidth("a"), 1);
  assert.equal(graphemeWidth("中"), 2);
  assert.equal(graphemeWidth("e\u0301"), 1);
  assert.equal(graphemeWidth("🚀"), 2);
  assert.equal(graphemeWidth("👨‍👩‍👧"), 2);
  assert.equal(visibleWidth("\x1b[34m你好ab\x1b[39m"), 6);
  assert.equal(visibleWidth(truncateWidth("\x1b[34m你好世界123\x1b[39m", 7)), 7);
});

test("wrapStyledLine preserves SGR styles across physical line breaks and never exceeds width", () => {
  const style = createStyle(true);
  const styled = `${style.blue("你好世界hello")} end`;
  const wrapped = wrapStyledLine(styled, 6);
  assert.ok(wrapped.length >= 3);
  for (const line of wrapped) {
    assert.ok(visibleWidth(line) <= 6, `line width exceeded 6: ${visibleWidth(line)}`);
  }
  assert.equal(stripSgr(wrapped.join("")), "你好世界hello end");
  assert.ok(wrapped[0]?.includes("\x1b[34m"));
  assert.ok(wrapped[0]?.endsWith("\x1b[0m"));
  assert.ok(wrapped[1]?.startsWith("\x1b[34m"));
});

test("ScreenRenderer performs line-level diff, scrollback commits, height clamping, and resize redraw", () => {
  const term = new MemoryTerminalIO({ columns: 40, rows: 6 });
  const renderer = new ScreenRenderer(term);

  // Frame 1: initial live zone
  renderer.render({
    liveLines: ["line 0", "line 1", "> hi"],
    cursor: { row: 2, col: 4 },
  });
  const firstOut = term.output();
  assert.ok(firstOut.includes(BSU) && firstOut.includes(ESU));
  assert.ok(firstOut.includes("line 0\nline 1\n> hi"));

  // Frame 2: only line 1 changed -> line 0 and line 2 should not be rewritten
  term.clearWrites();
  renderer.render({
    liveLines: ["line 0", "line 1 updated", "> hi"],
    cursor: { row: 2, col: 4 },
  });
  const diffOut = term.output();
  assert.ok(!diffOut.includes("line 0"));
  assert.ok(diffOut.includes("line 1 updated"));
  assert.ok(!diffOut.includes("> hi"));

  // Frame 3: cursor-only update -> no text lines rewritten
  term.clearWrites();
  renderer.render({
    liveLines: ["line 0", "line 1 updated", "> hi"],
    cursor: { row: 2, col: 3 },
  });
  const cursorOut = term.output();
  assert.ok(!cursorOut.includes("line 1"));
  assert.ok(cursorOut.includes("\r\x1b[3C"));

  // Frame 4: commitLines emitted into scrollback and live zone height clamped to rows - 1 = 5
  term.clearWrites();
  renderer.render({
    commitLines: ["committed entry"],
    liveLines: ["a", "b", "c", "d", "e", "f", "g"],
    cursor: { row: 6, col: 1 },
  });
  const commitOut = term.output();
  assert.ok(commitOut.includes("\r\x1b[Jcommitted entry\n"));
  assert.ok(commitOut.includes("… (3 lines above)"));
  assert.ok(!commitOut.includes("\na\n"));

  // Frame 5: resize triggers clean full redraw with new width
  term.clearWrites();
  term.resize(20, 6);
  renderer.render({
    liveLines: ["01234567890123456789012345"],
    cursor: { row: 0, col: 2 },
  });
  const resizeOut = term.output();
  assert.ok(resizeOut.includes("\r\x1b[J"));
  assert.ok(resizeOut.includes("0123456789012345678…"));

  renderer.finalize();
});

test("sanitizeInlineText and ScreenRenderer prevent embedded newlines and out-of-bounds height shrink", () => {
  const style = createStyle(false);
  assert.equal(sanitizeInlineText("a\r\nb\x1b[31m\nc"), "a b c");

  const qLines = formatQueuesStrip(
    { steer: [{ id: "1", kind: "steer", text: "line1\nline2", at: 1 }], followUp: [] },
    80,
    style,
  );
  assert.equal(qLines.length, 1);
  assert.equal(qLines[0]?.includes("\n"), false);

  assert.equal(toolSummary({ command: "echo safe\rrm -rf /" }).includes("\n"), false);
  assert.equal(toolSummary({ path: "foo\nbar" }).includes("\n"), false);

  // Height-only shrink (columns unchanged) clamps upward cursor movement to rows - 1
  const term = new MemoryTerminalIO({ columns: 40, rows: 20 });
  const renderer = new ScreenRenderer(term);
  const lines15 = Array.from({ length: 15 }, (_, i) => `row-${i}`);
  renderer.render({ liveLines: lines15, cursor: { row: 14, col: 0 } });
  term.clearWrites();
  term.resize(40, 8);
  renderer.render({ liveLines: ["injected\nline", "bottom"], cursor: { row: 1, col: 0 } });
  const shrinkOut = term.output();
  assert.ok(shrinkOut.includes("\x1b[7A"));
  assert.equal(shrinkOut.includes("\x1b[14A"), false);
  assert.ok(shrinkOut.includes("injected line"));
  renderer.finalize();
});

test("renderMarkdown preserves path globs and math while supporting nested fences and real italics", () => {
  const style = createStyle(true);
  const globLines = renderMarkdown("Check packages/*/dist/*.js and 2*3*4 and *real italic*.", 80, style);
  const plain = stripSgr(globLines.join("\n"));
  assert.ok(plain.includes("packages/*/dist/*.js"));
  assert.ok(plain.includes("2*3*4"));
  assert.ok(globLines[0]?.includes("\x1b[3mreal italic\x1b[23m"));

  const fenced = renderMarkdown("````markdown\n```ts\nconst x = 1;\n```\n````", 80, style);
  const plainFence = stripSgr(fenced.join("\n"));
  assert.ok(plainFence.includes("│ ```ts"));
  assert.ok(plainFence.includes("│ const x = 1;"));
  assert.ok(plainFence.includes("│ ```"));
});

test("formatApprovalBanner shows head of multi-line commands and both old/new edit_file lines", () => {
  const style = createStyle(false);
  const cmd = Array.from({ length: 10 }, (_, i) => (i === 0 ? "rm -rf ./important" : `echo step ${i}`)).join("\n");
  const cmdBanner = formatApprovalBanner(
    { type: "approval_request", id: "a1", name: "run_command", input: { command: cmd }, risk: "exec" },
    1,
    true,
    80,
    style,
  ).lines;
  assert.ok(cmdBanner.some((l) => l.includes("rm -rf ./important")));
  assert.ok(cmdBanner.some((l) => l.includes("(+2 more lines)")));

  const editBanner = formatApprovalBanner(
    {
      type: "approval_request",
      id: "a2",
      name: "edit_file",
      input: {
        path: "src/foo.ts",
        old_string: "const dangerous = true;\nline2",
        new_string: "a\nb\nc\nd\ne\nf",
      },
      risk: "write",
    },
    1,
    true,
    80,
    style,
  ).lines;
  assert.ok(editBanner.some((l) => l.includes("- const dangerous = true;")));
  assert.ok(editBanner.some((l) => l.includes("+ a")));
  assert.ok(editBanner.some((l) => l.includes("(+2 more added)")));
});

const liveAnswer = (text) => ({ kind: "assistant", reasoning: "", text, live: true });

// Re-rendering the whole answer on every frame made a long one stall the terminal.
test("formatLiveItems renders the finished lines of a streaming answer once", () => {
  let bullets = 0;
  const style = {
    ...createStyle(false),
    blue: (text) => {
      if (text === "•") bullets++;
      return text;
    },
  };
  const item = liveAnswer("- item\n".repeat(500));
  formatLiveItems([item], 80, style);
  assert.equal(bullets, 500);

  bullets = 0;
  item.text += "- last";
  const lines = formatLiveItems([item], 80, style);
  assert.equal(bullets, 1, "only the unfinished line is rendered again");
  assert.deepEqual(lines.slice(-2), ["• item", "• last"]);
});

test("a streaming answer looks the same as one rendered in a single go", () => {
  const style = createStyle(true);
  const document =
    "# Title\r\n\n- **bold** and `code`\n```js\nconst a = 1;\n\n```\n> quoted *text*\n---\n1. one\rtwo\n" +
    "wide 汉字汉字汉字汉字汉字汉字汉字汉字汉字汉字汉字汉字汉字汉字汉字汉字\n\u001b]0;a title\nover two lines\u0007after\n" +
    "````\n```\nstill fenced\n````\n\n";
  for (const [step, width] of [
    [1, 40],
    [3, 24],
    [11, 40],
  ]) {
    const item = liveAnswer("");
    for (let end = step; end < document.length + step; end += step) {
      item.text = document.slice(0, end);
      assert.deepEqual(
        formatLiveItems([item], width, style),
        formatLiveItems([liveAnswer(item.text)], width, style),
        `after ${end} characters, ${step} at a time`,
      );
    }
    // The terminal is resized, and later the same item is given different text.
    assert.deepEqual(formatLiveItems([item], 17, style), formatLiveItems([liveAnswer(item.text)], 17, style));
    item.text = "something else\nentirely\n";
    assert.deepEqual(formatLiveItems([item], 17, style), formatLiveItems([liveAnswer(item.text)], 17, style));
  }
});
