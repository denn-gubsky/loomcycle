import ReactMarkdown, { defaultUrlTransform } from "react-markdown";
import remarkGfm from "remark-gfm";
import type { Components } from "react-markdown";
import MermaidDiagram from "./Mermaid";
import remarkBareBreak from "../lib/remarkBareBreak";

// Markdown renders a chunk body as GitHub-flavored Markdown (RFC BN): headings,
// paragraphs, inline styles, links, fenced code, blockquotes, lists, TABLES, and
// ```mermaid diagrams. It uses react-markdown + remark-gfm; react-markdown is
// safe by default (it does not emit raw HTML — no rehype-raw — and its default
// urlTransform strips javascript:/other dangerous hrefs). ```mermaid fences
// render through the shared MermaidDiagram (lazy, securityLevel:"strict",
// graceful fallback to a code block). A bare <br> (a table cell's paragraph
// break, as an extraction writes it) is a line break (remarkBareBreak).

export default function Markdown({ source }: { source: string }) {
  return (
    <div className="md">
      <ReactMarkdown remarkPlugins={[remarkGfm, remarkBareBreak]} components={MD_COMPONENTS} urlTransform={urlTransform}>
        {source}
      </ReactMarkdown>
    </div>
  );
}

// An image src of data:image/* (not svg) or blob: is kept; the default transform
// would blank it. Everything else goes through the default (http, https, relative,
// mailto ...), and imgAllowed decides below which of those may load.
const INLINE_IMAGE = /^(?:data:image\/(?:png|jpe?g|gif|webp|avif)[;,]|blob:)/i;
function urlTransform(url: string, key: string): string {
  if (key === "src" && INLINE_IMAGE.test(url)) return url;
  return defaultUrlTransform(url);
}

// imgAllowed says an image may load: inline data, a blob, or the page's own
// origin. A chunk body is written by whoever can write a document, so a remote
// image in it would tell its host who read the page and when. It is shown as a
// link instead; a host that wants remote images allows them in its own CSP
// img-src and its own component (see the README).
function imgAllowed(src: string): boolean {
  if (INLINE_IMAGE.test(src)) return true;
  try {
    return new URL(src, window.location.href).origin === window.location.origin;
  } catch {
    return false;
  }
}

const MD_COMPONENTS: Components = {
  img({ src, alt }) {
    const url = typeof src === "string" ? src : "";
    if (url && imgAllowed(url)) return <img src={url} alt={alt ?? ""} />;
    if (!url) return <>{alt ?? ""}</>;
    return (
      <a href={url} target="_blank" rel="noopener noreferrer">
        {alt || url}
      </a>
    );
  },
  // react-markdown already sanitized the href; add target/rel for external links.
  a({ href, children }) {
    const url = href ?? "";
    const external = /^https?:\/\//i.test(url);
    return (
      <a href={url} target={external ? "_blank" : undefined} rel={external ? "noopener noreferrer" : undefined}>
        {children}
      </a>
    );
  },
  // Let the code renderer own the block wrapper so a mermaid fence isn't wrapped
  // in a <pre> (and a normal code block gets exactly one <pre>).
  pre({ children }) {
    return <>{children}</>;
  },
  code({ className, children }) {
    const lang = /language-(\w+)/.exec(className ?? "")?.[1];
    const raw = String(children ?? "");
    if (lang === "mermaid") {
      return <MermaidDiagram code={raw.replace(/\n$/, "")} />;
    }
    // Fenced block (has a language) or a multi-line block without one → <pre>.
    if (lang || raw.includes("\n")) {
      return (
        <pre className="md-pre">
          <code className={className}>{children}</code>
        </pre>
      );
    }
    return <code>{children}</code>; // inline
  },
};
