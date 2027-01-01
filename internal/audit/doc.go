// Package audit keeps the audit log: who did what, from where, and how it ended.
//
// The log is a file of JSON lines. Each holds the hash of the line before it and ends with its own,
// so Verify finds a changed, removed, inserted or moved line and names the first bad one.
//
// # What the chain cannot prove
//
// The hashes are unkeyed SHA-256. Anyone who can write the file can compute them, so a hash chain
// alone does NOT show that:
//
//   - the file was not rewritten from some point on, with new hashes;
//   - its end was not cut off, or the whole log replaced by a new one;
//   - its oldest records were not removed: someone who can append can add a retention record that
//     accounts for the gap, and anchors older than the new start are then not compared;
//   - a record is true: whoever controls the daemon can write what they like;
//   - a recovery record marks a real crash. Cutting the last line in half looks the same, so
//     Report lists every recovery for someone to look at.
//
// The first two are caught only if a recent hash is also kept where the writer of the file cannot
// change it. Options.AnchorSinks sends the latest one there periodically (a syslog server on
// another machine, for example), and VerifyOptions.Anchors checks the file against what was kept.
// Records newer than the last anchor are not protected.
//
// # Secrets
//
// An Event has no free-text field. Job commands are recorded only as HashCommand's digest and
// length; job environments, tokens and output are never recorded. Callers must not put secrets in
// names or IDs, which are cleaned of control characters and cut to size but otherwise kept.
//
// # Wiring it into the daemon
//
// Nothing calls this package yet. To wire it in:
//
//  1. Add an audit section to the config: path (in the state directory), size, age and retention
//     limits, and an optional syslog server. Open at startup and fail the start on error; Close
//     after the gRPC and HTTP servers have stopped. Pass OnError to slog and export Stats and
//     SyslogStats as metrics. Log Head at startup so the system log keeps an anchor too.
//
//  2. Add one interceptor for gRPC (unary and stream) and one for Connect, after authentication,
//     driven by RuleFor. The actor and role come from auth.FromContext, AuthMethod is "token" or
//     "none", Source is the peer address, and RequestID is a fresh UUID. Targets and the command
//     digest come from the request and, for new jobs, the response.
//
//     For a Required rule, Record a ResultRequested event before calling the handler and refuse
//     the call (codes.Unavailable) if that returns an error. Afterwards Record the outcome with
//     the same RequestID in BestEffort mode: the action has happened, so failing the call then
//     would mislead. For a BestEffort rule record only the outcome. For a DeniedOnly rule record
//     only refusals.
//
//  3. Authentication refuses a call before any later interceptor runs, so record those refusals
//     inside package auth: OnFailure must also pass the method and peer. Limit their rate,
//     because otherwise anyone who can reach the port can fill the log and, through retention,
//     push older records out.
//
//  4. Record the same way in what does not pass through the interceptors and changes state or
//     reveals jobs: the MCP tools (cancel_job above all) and any plain HTTP route.
//
//  5. Each master writes its own log; there is no cluster-wide chain. Only one process may write
//     a given path.
//
//  6. Add a command that runs VerifyFiles, with an option for anchors.
package audit
