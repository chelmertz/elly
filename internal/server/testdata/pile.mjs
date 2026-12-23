// Checks a pile's folding in headless chromium, against elly's own handler
// and CSP. Run by TestPagePile: node pile.mjs <chromium> <url>.
import { openPage } from "./cdp.mjs";

const [chromium, url] = process.argv.slice(2);
const { s, value, expect, close } = await openPage(chromium, url, `
    window.__opened = [];
    window.open = (u) => { window.__opened.push(String(u)); return null; };
`);
const press = async (key) => {
    const enter = key === "Enter";
    const base = { key, code: enter ? key : "Key" + key.toUpperCase(), windowsVirtualKeyCode: enter ? 13 : key.toUpperCase().charCodeAt(0) };
    await s("Input.dispatchKeyEvent", { type: "keyDown", ...base, text: enter ? "\r" : key });
    await s("Input.dispatchKeyEvent", { type: "keyUp", ...base });
};
const shown = "Array.from(document.querySelectorAll('.pr')).filter((e) => e.offsetParent !== null).map((e) => e.id).sort().join(' ')";
const all = "pr-o-r-1 pr-o-r-2 pr-o-r-3 pr-o-r-4 pr-o-s-9";
const head = "document.querySelector('.pile .toggle')";
const focused = "document.activeElement.closest('.pr, .pile')?.id";
const pile = await value("document.querySelector('.pile').id");
const filter = (q) => value(`(() => { const f = document.getElementById('filter'); f.value = '${q}'; f.dispatchEvent(new Event('input')); })()`);

await expect("a pile starts folded", shown, "pr-o-s-9");
await value(head + ".click()");
await expect("a click opens it", shown, all);
await expect("and says so", head + ".getAttribute('aria-expanded')", "true");
await value(head + ".click()");
await expect("a second click folds it", shown, "pr-o-s-9");

await value("document.activeElement.blur()");
for (let i = 0; i < 3 && await value(focused) !== pile; i++) await press("j");
await expect("j reaches the pile's line", focused, pile);
await press("Enter");
await expect("enter opens the pile", shown, all);
await expect("and no PR", "window.__opened", []);
await press("j");
await expect("j goes on into it, fewest threads first", focused, "pr-o-r-2");
await press("k");
await press("b");
await press("o");
await expect("o folds it, b does nothing to it", shown, "pr-o-s-9");

await filter("#3");
await expect("a filter shows a folded match", shown, "pr-o-r-3");
await expect("without the pile's line", "document.querySelector('.pile').offsetParent === null", true);
await filter("");
await expect("clearing it folds again", shown, "pr-o-s-9");

await value("location.hash = '#pr-o-r-4'; new Promise((r) => setTimeout(r, 100))");
await expect("a link to a row opens its pile", shown, all);
await expect("the CSP blocked nothing", "window.__csp", []);
close();
