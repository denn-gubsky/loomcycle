package erasure

import "context"

// A generated picture on a document's chunk keeps a record of what made it
// (RFC IT §4.8). The picture is the document's and stays, as do the model, its
// licence and the cost; what the person asked for (the prompt and the hashes of
// the pictures sent along) and that it was they who asked is cleared. A user's
// own scope goes whole with the user; what is left are pictures they had made
// for the tenant's other scopes. A document release records none of it.

// pictureRequestPlane is the plane key in the report and the result.
const pictureRequestPlane = "document_picture_requests"

const pictureRequestClear = `UPDATE chunk_assets SET generated_input = NULL, generated_by = NULL WHERE generated_by = ?`

// pictureRequestRows counts (clear false) or clears (clear true) the pictures
// of the tenant's scopes that subject's runs asked for.
func (s *Service) pictureRequestRows(ctx context.Context, tenant, subject string, clear bool) (int, error) {
	return s.docPlaneRows(ctx, tenant, "chunk_assets", clear,
		`SELECT COUNT(*) FROM chunk_assets WHERE generated_by = ?`,
		pictureRequestClear, subject)
}
