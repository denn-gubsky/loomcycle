package erasure

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The store tables that hold a person's rows, or only their name, beside the
// planes Execute deletes one by one (store.SubjectTraceStore). Each is in one of
// three states: its rows are the person's and are deleted; its rows are someone
// else's or the tenant's and lose the person's name; or it is kept, and said so
// in Retained. The census test in this package holds every column of the store
// that can name a person to one of them.

const subjectTracePlane = "subject_traces"

// retainedTrace says why a kept family stays and what removes it. %d is the
// count of its rows.
var retainedTrace = map[string]string{
	store.SubjectTraceKeptTeamOwners: "%d team subscription(s) keep this subject as the person whose access rules bind the " +
		"walks they start. Clearing the name would let those walks run under nobody's rules. Promote the team again as " +
		"someone else, or delete it. Retiring it keeps the name.",
	store.SubjectTraceKeptDefinitions: "%d stored version(s) of schedules and webhooks name this subject in the definition " +
		"(who a run acts for, or whose access rules bind it). A version is not edited after it is written, and nothing removes " +
		"one today: retiring the definition or making a new version stops its use and keeps the name.",
	store.SubjectTraceKeptPlacedBy: "%d credential(s) placed for other people keep this subject as who placed them: that name " +
		"decides who may replace the credential, so it is not cleared. Place the credential again as another operator, " +
		"or delete it.",
	store.SubjectTraceKeptMemoryChanges: "%d entr(ies) of the memory change log name this subject's memory scope and the keys " +
		"that changed, never a value. They tell a subscriber what was deleted, this erasure included, so they stay until " +
		"the log's own retention prunes them.",
	store.SubjectTraceKeptRunsElsewhere: "%d run(s) of this subject belong to a chat another person owns. The chat is theirs, " +
		"so the runs, their transcripts and the subject's id on them stay; they go when that chat is deleted.",
	store.SubjectTraceKeptSurfacePages: "%d workspace page record(s) of this subject are not deleted here. A live page is " +
		"closed by the erasure where workspaces are served; a closed record, with what the page last showed, goes at the " +
		"next purge of closed pages.",
	store.SubjectTraceKeptRunWorkspaces: "%d workspace(s) of this subject's runs are not deleted here: each goes with its run, " +
		"and the erasure ends the runs that are live.",
}

// retainedDeployment is said to every caller, whatever is stored: these tables
// belong to the whole deployment, so a count, or a sentence that appears only
// when there is something to count, would tell one tenant about the others.
var retainedDeployment = map[string]string{
	store.SubjectTraceKeptAlarmReaders: "a sign-in alarm keeps the id of the operator who marked it read, and goes when it is pruned. " +
		"Alarms belong to the whole deployment and were not changed.",
	store.SubjectTraceKeptStoredSnapshots: "a snapshot holds the whole instance as it was, so one taken before this erasure " +
		"still holds this subject's data, and restoring it brings the data back. An erasure does not edit or delete " +
		"snapshots, and any stored on this deployment were left as they are. An admin lists them with GET /v1/_snapshots " +
		"and deletes one with DELETE /v1/_snapshots/{id}; exported snapshot files are outside this deployment and are " +
		"deleted where they are kept.",
}

// deploymentCount is an admin's note beside retainedDeployment.
var deploymentCount = map[string]string{
	store.SubjectTraceKeptAlarmReaders:    "%d sign-in alarm(s) of this deployment carry this subject id as who read them, of whatever tenant.",
	store.SubjectTraceKeptStoredSnapshots: "%d snapshot(s) are stored on this deployment now.",
}

// deploymentNotes counts the deployment-wide families for an admin, and says
// nothing to anybody else: a caller with no principal (open mode) is not known
// to be one. The numbers go in the notes only. Deleted, Retained and Errors are
// copied into the erasure's audit record, which the subject's tenant can read.
func (s *Service) deploymentNotes(ctx context.Context, subject string) ([]string, error) {
	if p, ok := auth.PrincipalFromContext(ctx); !ok || !auth.HasScope(p.Scopes, auth.ScopeAdmin) {
		return nil, nil
	}
	n, err := s.Store.SubjectTraceCountDeployment(ctx, subject)
	if err != nil {
		return nil, err
	}
	var notes []string
	for _, f := range store.SubjectTraceDeploymentFamilies() {
		notes = append(notes, fmt.Sprintf(deploymentCount[f], n[f]))
	}
	return notes, nil
}

// retainedMessageContent goes with cleared publisher names.
const retainedMessageContent = "messages this subject published to channels that are not theirs stay, with the subject's name " +
	"cleared from the publisher field. What a message says is not read or changed; it goes by the channel's own bounds " +
	"(max_messages, ttl) or when the channel is deleted."

// retainedNotLookedAt is said on every erasure: places that can hold the person
// and that no erasure reads, so there is no count to give. The response calls
// itself the only record of what was not reached, so it has to name them.
var retainedNotLookedAt = []struct{ key, text string }{
	{"written_text", "text the subject wrote in the tenant's or an agent's documents, and in other people's, stays: their name is " +
		"cleared as its author and the words are the document's. The same holds for rows an agent keeps in its own SQL tables, and for " +
		"the note on an invitation, a guest membership or a release. " +
		"Edit or purge the document to remove them."},
	{"volume_files", "files the subject uploaded, or their runs wrote, to a shared volume or workspace stay as they are; only the " +
		"record of who wrote them is cleared. Delete the files in the volume."},
	{"definition_text", "a subject id written inside an access rule, an agent's, skill's or team's definition, or a config file " +
		"was not looked for. Edit the definition; its stored earlier versions keep the text."},
	{"evaluations_written", "evaluations the subject's runs wrote about other people's runs stay with those runs."},
	{"rows_of_deleted_chats", "evaluations of, and memory queued from, a chat that was deleted before this erasure (by retention or by " +
		"hand) can no longer be traced to the subject and were not looked for."},
	{"outside_deployment", "server logs, exported traces and metrics, database backups, retention exports, what model providers and " +
		"other services were sent: an erasure reaches none of them. Each goes by its own retention."},
	// Whether another tenant names the subject is not this tenant's to learn, so
	// the answer does not depend on it.
	{"other_tenants", retainedOtherTenants},
}

const retainedOtherTenants = "an erasure covers one tenant. What another tenant holds about the same person was not looked at " +
	"and is not reported here: a guest membership made there for this account, and the name of an operator who worked " +
	"across tenants, on what they made or promoted there. Erase the person in that tenant too."

// eraseSubjectTraces deletes and clears on a live run and counts on a dry one.
// It reads the subject's chats and runs, so it goes before they are deleted;
// false means it did not finish, and the chats have to stay for the re-run.
func (s *Service) eraseSubjectTraces(ctx context.Context, tenant, subject string, dryRun bool, res *Result, fail func(string, error)) bool {
	var (
		n   map[string]int
		err error
	)
	if dryRun {
		n, err = s.Store.SubjectTraceCount(ctx, tenant, subject)
	} else {
		n, err = s.Store.SubjectTraceErase(ctx, tenant, subject)
	}
	if err != nil {
		fail(subjectTracePlane, err)
	}
	// Each table is its own transaction, so a failed erase still says what went.
	for _, f := range store.SubjectTraceErasedFamilies() {
		res.Deleted[f] = n[f]
	}
	if n[store.SubjectTraceChannelPublisher] > 0 {
		res.Retained["channel_messages_elsewhere"] = retainedMessageContent
	}
	return err == nil
}

// retainSubjectTraces names what is left. Execute calls it last, so it counts
// what the erasure really left.
func (s *Service) retainSubjectTraces(ctx context.Context, tenant, subject string, res *Result, fail func(string, error)) {
	for _, r := range retainedNotLookedAt {
		res.Retained[r.key] = r.text
	}
	n, err := s.Store.SubjectTraceCount(ctx, tenant, subject)
	if err != nil {
		fail(subjectTracePlane, err)
	}
	for _, f := range store.SubjectTraceKeptFamilies() {
		if n[f] > 0 {
			res.Retained[f] = fmt.Sprintf(retainedTrace[f], n[f])
		}
	}
	for f, text := range retainedDeployment {
		res.Retained[f] = text
	}
	notes, err := s.deploymentNotes(ctx, subject)
	if err != nil {
		fail(subjectTracePlane, err)
	}
	res.Notes = append(res.Notes, notes...)
	if s.SqlMem == nil {
		return
	}
	switch n, err := s.releaseRowNames(ctx, tenant, subject); {
	case err != nil:
		fail(releaseRowNamesPlane, err)
	case n > 0:
		res.Retained[releaseRowNamesPlane] = fmt.Sprintf(retainedReleaseRowNames, n)
	}
}

// reportSubjectTraces is the report's count of every family: what an erasure
// removes in tier 1, what it keeps as notes.
func (s *Service) reportSubjectTraces(ctx context.Context, tenant, subject string, set func(string, int64), fail func(string, error)) []string {
	var notes []string
	for _, r := range retainedNotLookedAt {
		notes = append(notes, r.text)
	}
	for _, f := range store.SubjectTraceDeploymentFamilies() {
		notes = append(notes, retainedDeployment[f])
	}
	counts, err := s.deploymentNotes(ctx, subject)
	if err != nil {
		fail(subjectTracePlane, err)
	}
	notes = append(notes, counts...)
	n, err := s.Store.SubjectTraceCount(ctx, tenant, subject)
	if err != nil {
		fail(subjectTracePlane, err)
		return notes
	}
	for _, f := range store.SubjectTraceErasedFamilies() {
		set(f, int64(n[f]))
	}
	for _, f := range store.SubjectTraceKeptFamilies() {
		if n[f] > 0 {
			notes = append(notes, fmt.Sprintf(retainedTrace[f], n[f]))
		}
	}
	return notes
}
