// Every published React package's stylesheet, as a host app imports it.
import "@loomcycle/code-editor/styles.css";
import "@loomcycle/def-fields/styles.css";
import "@loomcycle/explorer/styles.css";
import "@loomcycle/library/styles.css";
import "@loomcycle/loomboard/styles.css";
import "@loomcycle/memory-view/styles.css";
import "@loomcycle/universe/styles.css";

export default function RootLayout({ children }) {
  return (
    <html>
      <body>{children}</body>
    </html>
  );
}
