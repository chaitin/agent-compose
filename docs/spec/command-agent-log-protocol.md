# SDK Agent events inside scheduler commands

Scheduler command requests with an available durable cell log set `agentEvents: true`.
Ephemeral invocations or unavailable log sinks keep the existing SDK transcript
behavior rather than dropping structured events without storing them. The command runtime sets
`AGENT_COMPOSE_COMMAND_AGENT_EVENTS=1` for the child process. SDK `runtime.agent`
then requests `AGENT_COMPOSE_RUNTIME_OUTPUT=frames` from the prompt subprocess
and forwards records on stderr as `\x1e__AC_AGENT_FRAME__` followed by one JSON
object and a newline. `\x1e` is a literal record-separator byte, allowing a record
after ordinary stderr without adding a visible newline. This reserved marker
is the discriminator; unmarked JSON is always ordinary output.

Each record carries `v: 1`, an SDK-generated `invocationId`, a monotonically
increasing `seq` starting at zero, and `type`: `started` (prompt and provider),
`agent_event` (neutral event), `agent_turn_completed` (final text and stop reason),
or `error` (code and message). The SDK collapses the prompt runtime's terminal
`agent_turn_completed` / `result` pair into one completion record. Frames are
bounded to 8 MiB; split markers, split UTF-8 and split records are handled
incrementally.

Damaged records never decide the command's outcome. Several processes that
share one stderr (for example `node a.js & node b.js & wait`) can interleave
records larger than the pipe's atomic write size; before this protocol such a
script only produced mixed text, so it must keep succeeding. Decoders drop an
invalid, oversized or torn record, and when another record's marker appears
inside a damaged line they resume decoding from that marker. The daemon then
treats a sequence gap, a duplicate start or a record after completion as lost
history: it records an `agent_events_lost` error on that invocation, ends it
as interrupted and ignores its later records. Records that cannot be attributed
to a started invocation produce one `agent_events_lost` error on the cell.
Interleaving can leave fragments of a damaged record in ordinary stderr. A
single process may run concurrent SDK calls safely, since its writes do not
interleave.

The command runtime strips these records before stdout/stderr/output capture
and artifact writes, forwarding them as control records on its own stderr
(or `command_agent` frames in the stream transport). The daemon writes standard
runlog entries to `schedulers/<sid>/runs/<srid>/cells/<cell>.log.jsonl`; both disk
entries and `RunLogEntry` carry `invocation_id`. Each invocation has independent
text reconciliation and tool IDs. Its completion never completes the command;
the process exit code still determines command success. Commands that catch an
SDK failure may continue. Missing terminal frames are marked interrupted when
the command ends. No Agent Run is synthesized for nested SDK calls.

Direct Agent Runs and project-backed `scheduler.agent` calls keep their own
`runs/<run_id>/run.log.jsonl` files. This command protocol does not change their
ownership or scheduler-run association. Project-backed `scheduler.agent` results
and started/completed/failed event payloads expose `projectRunId` so clients can locate those
independent logs without inferring an Agent Run ID from a cell ID.
Standalone SDK callers keep the legacy
result contract. Older guests ignoring frame mode retain a final-result fallback
but cannot supply detailed tool events. Scripts must preserve the reserved stderr
records; redirecting or suppressing that stream prevents event collection.

Recovery of Agent Runs continues to use in-log commit records. This protocol
does not add a checkpoint sidecar or an execution snapshot in the database.
