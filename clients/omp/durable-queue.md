# OMP durable queue

The Foldport extension provides `/durable-queue` in the main interactive OMP session.

- `/durable-queue steer <text>` stages text for native steering.
- `/durable-queue follow-up <text>` stages text for native follow-up delivery.
- `/durable-queue list` shows pending and uncertain prompts and their IDs on the active branch.
- `/durable-queue resume <id>` submits one pending prompt to OMP with its saved delivery mode. Run it during an active turn to use that mode's native scheduling behavior.
- `/durable-queue cancel <id>` cancels one pending prompt before submission.

OMP shows pending and uncertain counts when opening a session or returning to a branch that contains them. Each submission requires an explicit `resume`, including after a restart. A pending prompt belongs to its original session file and branch. A reset or fork does not expose inherited prompts for dispatch.

Foldport records the attempt before calling OMP. An interrupted or failed handoff can leave an `uncertain` item. Check the transcript and OMP's queue before deciding whether to enter that text again as a new prompt. A successful handoff transfers the prompt to OMP's native queue, where native cancellation and scheduling apply. The Foldport record remains consumed even if the native queue is later cleared or lost.

Native editor submissions, including Alt+Enter follow-ups and queue shortcuts, use OMP's built-in queue. The installed extension SDK exposes no hook covering all native enqueue and cancellation paths. Use the explicit commands for prompts you want to stage durably. Intercom deliveries retain their own deferred-delivery and receipt handling.
