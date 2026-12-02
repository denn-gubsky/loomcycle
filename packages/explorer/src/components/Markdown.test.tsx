// @vitest-environment happy-dom
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { expect, it } from "vitest";
import Markdown from "./Markdown";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function render(source: string): HTMLElement {
  const el = document.createElement("div");
  const root = createRoot(el);
  act(() => root.render(createElement(Markdown, { source })));
  return el;
}

it("shows a bare <br> in a table cell as a line break", () => {
  const el = render("| Basic |\n|---|\n| No test plan<br>Few runs<BR/>Reports |\n");
  const td = el.querySelector("td");
  expect(td?.querySelectorAll("br").length).toBe(2);
  expect(td?.textContent).toBe("No test plan\nFew runs\nReports");
});

it("leaves other raw HTML unrendered, a <br> with attributes included", () => {
  const el = render("| a<br onclick=x>b | <b>c</b> |\n|---|---|\n");
  expect(el.querySelector("[onclick]")).toBeNull();
  expect(el.querySelector("br")).toBeNull();
  expect(el.querySelector("b")).toBeNull();
});

// A chunk body is data from anyone who can write a document; a remote image in
// it is a beacon that tells its host who opened the page and when.
function renderAt(source: string): HTMLElement {
  (window as unknown as { happyDOM: { setURL(u: string): void } }).happyDOM.setURL("https://app.example.test/ui/");
  return render(source);
}

it("shows a same-origin, data: or blob: image and nothing else as an image", () => {
  const el = renderAt(
    "![a](/files/a.png) ![b](data:image/png;base64,iVBORw0KGgo=) ![c](blob:https://app.example.test/1f2e) ![d](rel/d.png)",
  );
  const srcs = [...el.querySelectorAll("img")].map((i) => i.getAttribute("src"));
  expect(srcs).toEqual(["/files/a.png", "data:image/png;base64,iVBORw0KGgo=", "blob:https://app.example.test/1f2e", "rel/d.png"]);
});

it("renders a remote image as a link and loads nothing", () => {
  const el = renderAt("![tracker](https://evil.example/pixel.png) ![p](//evil.example/p.png) ![s](http://app.example.test.evil/x.png)");
  expect(el.querySelector("img")).toBeNull();
  const links = [...el.querySelectorAll("a")].map((a) => a.getAttribute("href"));
  expect(links).toEqual(["https://evil.example/pixel.png", "//evil.example/p.png", "http://app.example.test.evil/x.png"]);
  expect(el.textContent).toContain("tracker");
});
