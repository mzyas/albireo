import assert from "node:assert/strict";
import test from "node:test";
import { activeTrigger, applyCompletion, Composer, formatMention, KeyParser } from "../dist/index.js";

test("KeyParser handles split escape chunks, lone Esc disambiguation, newlines, and Bracketed Paste", async () => {
  const events = [];
  const parser = new KeyParser((ev) => events.push(ev), 15);
  try {
    // Split arrow-up across two chunks
    parser.feed("\x1b[");
    parser.feed("A");
    assert.deepEqual(events.pop(), { type: "key", name: "up" });

    // Shift+Enter (CSI u), Alt+Enter, Ctrl+J, Enter
    parser.feed("\x1b[13;2u");
    assert.deepEqual(events.pop(), { type: "key", name: "enter", shift: true });

    parser.feed("\x1b\r");
    assert.deepEqual(events.pop(), { type: "key", name: "enter", alt: true });

    parser.feed("\n");
    assert.deepEqual(events.pop(), { type: "key", name: "j", ctrl: true });

    parser.feed("\r");
    assert.deepEqual(events.pop(), { type: "key", name: "enter" });

    // Bracketed paste split across chunks
    parser.feed("\x1b[200~line1\r\n");
    parser.feed("line2\x1b[201~");
    assert.deepEqual(events.pop(), { type: "paste", text: "line1\r\nline2" });

    // Kitty key-release events (:3) are ignored while press events pass through
    parser.feed("\x1b[97;1:3u");
    parser.feed("\x1b[1;1:3A");
    assert.equal(events.length, 0);
    parser.feed("\x1b[97;1:1u");
    assert.deepEqual(events.pop(), { type: "key", name: "char", text: "a" });

    // Lone Escape resolves after timeout
    parser.feed("\x1b");
    assert.equal(events.length, 0);
    await new Promise((r) => setTimeout(r, 35));
    assert.deepEqual(events.pop(), { type: "key", name: "escape" });
  } finally {
    parser.dispose();
  }
});

test("Composer supports CJK/Emoji grapheme editing, multi-line vertical movement, history, and completions", () => {
  const c = new Composer();
  c.insert("你好👨‍👩‍👧a");
  assert.equal(c.text, "你好👨‍👩‍👧a");

  // Backspace deletes whole ASCII and Emoji ZWJ grapheme cleanly
  c.backspace();
  assert.equal(c.text, "你好👨‍👩‍👧");
  c.backspace();
  assert.equal(c.text, "你好");

  // Multi-line editing + cursor width calculation
  c.setText("first\n第二行");
  const laid = c.layout(20, "> ", "  ", 2, 6);
  assert.deepEqual(laid.lines, ["> first", "  第二行"]);
  assert.deepEqual(laid.cursor, { row: 1, col: 8 }); // prefix(2) + "第二行"(6)

  // Move up moves to line 0 instead of history; moving up again accesses history
  c.pushHistory("older prompt");
  c.setText("top\nbottom");
  c.moveUp(40, 2);
  assert.equal(c.caret, 3); // end of "top"
  c.moveUp(40, 2);
  assert.equal(c.text, "older prompt");
  c.moveDown(40, 2);
  assert.equal(c.text, "top\nbottom");

  // Triggers & completion replacement
  const mentionText = "inspect @src/ap";
  const trig = activeTrigger(mentionText, mentionText.length);
  assert.deepEqual(trig, { kind: "mention", query: "src/ap", start: 8, end: 15 });
  const applied = applyCompletion(mentionText, trig, formatMention("src/my app.ts"));
  assert.equal(applied.text, 'inspect @"src/my app.ts" ');

  const cmdTrig = activeTrigger("/mo", 3);
  assert.deepEqual(cmdTrig, { kind: "command", query: "mo", start: 0, end: 3 });
  assert.equal(activeTrigger("hello /mo", 9), null);

  // Leading newline at caret === 0 stays at 0 for moveHome and deleteToStart
  c.setText("\nabc", 0);
  c.moveHome();
  assert.equal(c.caret, 0);
  c.deleteToStart();
  assert.equal(c.text, "\nabc");
  assert.equal(c.caret, 0);
});
