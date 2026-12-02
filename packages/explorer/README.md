# @loomcycle/explorer

The loomcycle Document and Path explorer as a React component set.

## Images in Markdown

Chunk bodies are written by whoever can write a document, so the explorer does
not let a body make the reader's browser fetch from another host. A Markdown
image loads only when it is on the page's own origin or inline (`data:image/png`,
`jpeg`, `gif`, `webp`, `avif`; `blob:`). Any other image is rendered as a link.

Host pages should back this with a Content-Security-Policy that limits where
images may come from, for example:

```
Content-Security-Policy: img-src 'self' data: blob:
```

A host that wants remote images in documents must opt in itself: widen `img-src`
to the hosts it trusts and supply its own renderer; the explorer does not.
