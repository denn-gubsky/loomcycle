// OntologyFormatHelp states the document's format rather than leaving it to be inferred
// from a template — guessing it was half of the report that the ontology was unusable.
export default function OntologyFormatHelp() {
  return (
    <details className="settings-help">
      <summary>How the document is written</summary>
      <p>
        <strong>Sections.</strong> Each top-level heading may open a section by putting{" "}
        <code>@section classes</code>, <code>relations</code>, <code>schemes</code> or{" "}
        <code>instances</code> on its first line. A document with no <code>@section</code> is
        all classes.
      </p>
      <p>
        <strong>Classes.</strong> A heading names a class and each <code>- `field`</code>{" "}
        bullet declares a field; prose around them is documentation. Nest a heading to make a
        subclass: it inherits every field above it, and a search for the general class also
        finds the specific ones. Reuse a standard type&rsquo;s name to override it.{" "}
        A class under <code>Document</code> types documents rather than facts, with{" "}
        <code>@title_pattern</code>, <code>@identifier_pattern</code>,{" "}
        <code>@citation_grammar</code> and <code>@anchor_grammar</code>.
      </p>
      <p>
        <strong>Grammars</strong> sit in the classes section under a heading{" "}
        <code>grammar:&lt;name&gt;</code>, one rule per line: <code>pattern:</code> and{" "}
        <code>resolve:</code> for citations, <code>scope: &lt;pattern&gt; =&gt; &lt;alt&gt; |
        &lt;alt&gt;</code> and <code>anchor: …</code> to key a document&rsquo;s parts.
      </p>
      <p>
        <strong>Relations</strong> nest as sub-kinds (<em>amends</em> under <em>changes</em>);{" "}
        <strong>schemes</strong> nest concepts broader to narrower, without inheritance;{" "}
        <strong>instances</strong> are the real organisations, units and posts, each naming its
        class with <code>@a &lt;class&gt;</code>, adopted into memory on confirm.
      </p>
      <p>
        Changes take effect on the next run once the document is confirmed. Revise the document
        in place: a replacement document gives every concept a new id. Each confirm and each
        applied change keeps a copy of the ontology as a release, listed and compared under{" "}
        <em>releases</em>.
      </p>
    </details>
  );
}
