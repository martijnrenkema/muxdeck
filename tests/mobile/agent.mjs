// Stands in for an agent's input box: a grey suggestion at the cursor that
// the right arrow turns into typed text, a moment later as a real TUI does.
// Every Enter is written to the file given as the first argument.
import { appendFileSync } from "node:fs";
const out = process.argv[2];
const text = "run the tests and commit";
let typed = "";
const draw = () => {
  const input = typed || `\x1b[2m${text}\x1b[22m`;
  process.stdout.write(`\x1b[2J\x1b[8;1H${"─".repeat(20)}\x1b[9;1H\u276f\u00a0${input}\x1b[10;1H${"─".repeat(20)}\x1b[9;${3 + typed.length}H`);
};
process.stdin.setRawMode(true);
process.stdin.on("data", (b) => {
  const s = b.toString();
  if (/^\x1b[[O]C/.test(s)) setTimeout(() => { typed ||= text; draw(); }, 200);
  else if (s === "\r") { appendFileSync(out, `${typed || "(empty)"}\n`); typed = ""; draw(); }
  else if (s === "\x03") process.exit();
  else { typed += s; draw(); }
});
process.stdout.on("resize", draw);
draw();
