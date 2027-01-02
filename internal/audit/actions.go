package audit

// ActionSpec says what an entry's details may hold.
type ActionSpec struct{ Details []string }

// Actions lists every action. Names are part of the public API: do not rename
// them without a schema version change.
var Actions = map[string]ActionSpec{
	"object.applied":       {[]string{"change", "revision", "previousRevision", "transaction"}},
	"object.deleted":       {[]string{"revision"}},
	"object.denied":        {[]string{"code"}},
	"run.created":          {[]string{"team", "interactive"}},
	"run.paused":           {},
	"run.resumed":          {},
	"run.cancelled":        {},
	"run.finished":         {[]string{"phase"}},
	"run.budgetChanged":    {[]string{"before", "after"}},
	"task.created":         {[]string{"assignee"}},
	"task.finished":        {[]string{"phase"}},
	"task.blocked":         {[]string{"limit"}},
	"task.resumed":         {},
	"review.requested":     {[]string{"round", "reviewer"}},
	"review.decided":       {[]string{"round", "decision"}},
	"agent.started":        {[]string{"epoch"}},
	"agent.paused":         {[]string{"limit"}},
	"agent.resumed":        {},
	"agent.failed":         {[]string{"restarts"}},
	"agent.staleEpoch":     {[]string{"attempted", "current"}},
	"failure.escalated":    {[]string{"class", "failures", "action", "told"}},
	"message.denied":       {[]string{"kind", "to", "type"}},
	"message.deadLettered": {[]string{"kind"}},
	"message.read":         {},
	"message.resent":       {[]string{"kind", "resendOf"}},
	"message.discarded":    {},
	"operator.messaged":    {[]string{"message"}},
	"tool.denied":          {[]string{"rule", "arguments", "argumentsSize", "argumentsHash"}},
	"tool.started":         {[]string{"server", "effect", "attempt", "arguments", "argumentsSize", "argumentsHash"}},
	"tool.finished":        {[]string{"server", "effect", "resultHash", "artifacts", "argumentsSize", "argumentsHash"}},
	"tool.tested":          {[]string{"revision"}},
	"tool.accepted":        {[]string{"tools", "revision"}},
	"workspace.expired":    {[]string{"runs", "commits", "records", "workItems", "artifacts"}},
	"workspace.pushed":     {[]string{"from", "to", "added", "changed", "deleted"}},
	"workspace.read":       {[]string{"part", "path", "commit", "from", "to", "collection"}},
	"artifact.read":        {[]string{"artifact"}},
	"transcript.read":      {},
	"audit.queried":        {[]string{"filter"}},
	"token.created":        {},
	"auth.failed":          {},
	"secret.set":           {[]string{"key", "change"}},
	"secret.deleted":       {[]string{"key"}},
	"secret.fetched":       {[]string{"key", "purpose"}},
}

var outcomes = map[string]bool{"allowed": true, "denied": true, "succeeded": true, "failed": true, "unknown": true}
