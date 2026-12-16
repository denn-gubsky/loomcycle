import { UniverseNavigator, groupHex } from "@loomcycle/universe";
import "@loomcycle/universe/styles.css";
import { useKnowledgeT } from "../i18n/knowledge";

// TaxonomyStudioMap is the taxonomy studio's map (RFC HU P6): the tenant's
// documents placed by the draft's lens, coloured by their cluster at one level,
// with a lasso. Its own module so the studio lazy-loads it — three.js stays out
// of the main bundle, as UniverseNavigatorPane does for the Documents page. The
// legend is here too, so groupHex comes from the same lazy chunk.

// The same transport as PathTreeView's cookieFetch: the Web UI's session cookie,
// a 401 bounces to the login page. Module scope keeps its identity stable (the
// navigator memoizes its client on it).
const cookieFetch: typeof fetch = async (input, init) => {
  const r = await fetch(input, { ...init, credentials: "same-origin" });
  if (r.status === 401) {
    window.location.assign("/ui/login");
    return new Promise<Response>(() => {});
  }
  return r;
};

export interface TaxonomyStudioMapProps {
  lens: string;
  colourBy: Record<string, string>;
  legend: { key: string; name: string }[];
  onLasso: (documentIds: string[]) => void;
  reloadToken?: number;
}

export default function TaxonomyStudioMap({ lens, colourBy, legend, onLasso, reloadToken }: TaxonomyStudioMapProps) {
  const t = useKnowledgeT();
  return (
    <div className="taxonomy-studio-map">
      <div className="taxonomy-studio-map-canvas">
        <UniverseNavigator
          connection={{ baseUrl: "", fetch: cookieFetch }}
          scope="tenant"
          lens={lens}
          colourBy={colourBy}
          onLasso={onLasso}
          reloadToken={reloadToken}
        />
      </div>
      {legend.length > 0 && (
        <ul className="taxonomy-studio-legend" aria-label={t("knowledge.studio.legend")}>
          {legend.map((g) => (
            <li key={g.key}>
              <span className="taxonomy-studio-swatch" style={{ background: groupHex(g.key) }} />
              {g.name}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
