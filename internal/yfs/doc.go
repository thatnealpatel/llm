// Package yfs keeps one home directory layout on every sandbox. Files
// under the one-letter directories of your home appear on every other
// sandbox, so you can leave work in one place and pick it up from
// another.
//
// Each path has one of two owners. Unmanaged files are plain files that
// supermarket's YFS store keeps and every sandbox edits in place.
// Gerrit projects are directories whose contents come from Gerrit; each
// sandbox keeps them at the accepted tip. The two never mix: a path
// belongs to a Gerrit project if supermarket's map says so, and is
// unmanaged otherwise.
//
// `yahd` does the work on each enrolled sandbox. You do not start or
// schedule anything.
//
// # What replicates
//
// The roots are the home directories ~/a through ~/z, except ~/s.
// Regular files under a root replicate. So do the standing policy files
// ~/.config/yah/system.md and ~/.config/yah/<key>/system.md. An edit to
// the global file on any enrolled sandbox changes policy for all projects
// on every enrolled sandbox. Custom /system profiles in ~/.config/yah/sys/*.md
// also replicate. Three Claude files are shared the same way:
// ~/.claude/CLAUDE.md, ~/.claude/settings.json, and ~/.claude/statusline-command.sh.
// Nothing else under ~/.claude replicates. Use regular files at these
// paths: YFS removes a symlink at a shared file but never follows it.
//
// These stay on the host where you made them:
//
//   - ~/s and everything else outside the roots except the files listed above.
//   - Any path with a component named .git, .jj, .lake, .yah, or .yfs.
//   - Names that are not valid UTF-8, or that contain a backslash, a
//     tab, or a control character.
//   - Files larger than 8 GiB. The upload is refused and logged once.
//
// These exclusions apply to unmanaged files. A Gerrit project holds
// whatever its commit holds.
//
// Use ~/s for clones, virtual environments, node_modules, and datasets.
//
// # Unmanaged files
//
// About once a second `yahd` applies the changes other sandboxes made
// and uploads yours. A change usually reaches the other sandboxes about
// a second later.
//
// Files move whole. Only the contents and the executable bit travel;
// ownership, timestamps, and other permission bits do not. An empty
// directory does not replicate. When a delete from another sandbox
// leaves a directory empty on yours, the directory is removed.
//
// The last writer wins. If two sandboxes write the same file, the later
// upload replaces the earlier one everywhere. If you change a file
// while another sandbox's change to it is arriving, yours is kept and
// uploaded as the newest version. An edit made at the instant the
// incoming file is installed can be lost. Deletes propagate the same
// way.
//
// A replicated tree holds regular files and directories and nothing
// else:
//
//   - A symlink is deleted and the deletion is logged. Tools that
//     create symlinks will break; run them in ~/s.
//   - A hardlinked file replicates as an ordinary file. The other
//     sandboxes get independent copies.
//   - A FIFO, socket, device, or unreadable file is skipped and logged
//     once.
//
// A root that goes missing while it still has replicated files stops
// replication with [ErrMissingRoot] until you recreate the directory,
// so moving a root aside does not delete it everywhere. Replacing a
// root with a symlink does: the link is removed, the root counts as
// emptied, and its files are deleted everywhere.
//
// Supermarket keeps replaced and deleted versions for seven days,
// except under a directory that becomes a Gerrit project, whose history
// is dropped at once. There is no command to restore one.
//
// # Gerrit projects
//
// Supermarket's map assigns directories under the roots to Gerrit
// projects. To see which directories are projects on this sandbox, run:
//
//	jq .policy.projects ~/.yfs/state.json
//
// Every fifteen seconds, for each mapped directory, `yahd` fetches the
// project's main or master branch into a store at ~/.yah/vcs/<key> and
// resets the directory to that commit. Tracked files return to the
// commit. Untracked files and directories are removed unless the
// project's .gitignore covers them, and a .git at the top of the
// directory is always removed. A project with both branches, or with
// neither, is an error and its directory is not updated.
//
// Fifteen seconds is how often yahd checks, not a promise. Directories
// are handled one after another, a fetch can be slow or fail, and the
// first copy of a large project takes minutes.
//
// Edits in a project directory are not durable, on purpose. You can
// read, build, and run tests there, and build output that the project
// ignores stays on your sandbox. Anything else you write disappears at
// the next reset. The directory is not a repository, so there is
// nothing to commit from.
//
// Each mapped directory has its own store, even when two directories
// map to the same project. A store holds the full history of that
// branch.
//
// # Changing a project
//
// From inside a project directory, run:
//
//	yah fs workspace
//
// It prints the path of a private jj workspace at the project's current
// tip, under ~/.yah/jj. Edit and commit there. See [Workspace]. Then
// run:
//
//	yah fs propose
//
// It uploads the workspace's unsubmitted commits to Gerrit for review.
// Once a change is submitted, every sandbox's copy of the project shows
// it at its next reset.
//
// To revise an existing Gerrit change, run this in its mapped directory:
//
//	yah fs checkout <num>
//
// It prints the path of a private workspace editing the current patch set
// itself, not a new change on top. Edit there and run yah fs propose to
// upload a new patch set. Checkout does not rebase the change or upload
// its parents. The change must target the default branch used by propose.
//
// # Tracking a directory
//
// To put an unmanaged directory under version control, run this inside
// it:
//
//	yah fs track <name>
//
// Do not run git init or git clone in a replicated directory: the
// working files would replicate as loose files and the repository would
// not.
//
// Track creates the Gerrit project agent/<name>. Use slash-separated
// lowercase DNS labels, for example tools/demo. An existing Gerrit
// project of the same name is not reused. The first commit holds the
// files that replicate, as they are on your sandbox when you run it.
// Agents can submit changes to the project without human review.
// See [TrackAgent].
//
// The command returns once supermarket has created the project, added
// the mapping, and dropped the unmanaged copies and their history. At
// its next reset the directory is a Gerrit project on every sandbox,
// including yours.
//
// Track refuses:
//
//   - A root itself, or a directory that contains or lies inside a
//     project.
//   - A directory with a .git or .jj anywhere beneath it. The error
//     names the path.
//   - A replicating file or directory named .git in any letter case.
//
// Files that were not replicating are not in the first commit. After
// the conversion they are removed with other untracked files unless a
// .gitignore in the first commit covers them.
//
// If track fails after making its store, it leaves the store, and the
// error names its directory and what to check. Do what the error says
// before you try again. A change another sandbox makes to the directory
// while track runs can be lost.
//
// On a host tagged tag:yah-privileged, `yah fs track <project>` instead enrolls
// an existing checkout and maps its path. See [TrackingPath] and [MapProject].
//
// # Untracking a directory
//
// On the trusted host, remove an exact mapping with:
//
//	yah fs untrack a/project
//
// The trusted authority publishes the removal immediately. Before its next
// scan, each enrolled sandbox compares the fetched map with its saved policy
// and removes the retired projection (including ignored files), its jj store,
// projection index, and private workspaces in every session, with their .reap
// markers. Empty projection parents are pruned. Cleanup errors stop the sync
// and are retried before scanning; offline sandboxes do this when they return.
// A replica with mapped paths refuses an empty map and logs an error instead
// of deleting all its projections. Removing a row by hand and restarting the
// authority has the same effect as untrack.
//
// Gerrit projects, history, open changes, other mappings, and keyed system.md
// files are not removed. Unproposed edits in removed workspaces are lost,
// including in running sessions. There is no confirmation prompt. New
// mappings are not projected until cleanup finishes. A remove and re-add
// of the same path between fetches cannot be observed from snapshots.
//
// # Lean build caches
//
// A project directory with a lakefile.lean or lakefile.toml has a lock
// at .lake/lockfile. Build there only while holding it:
//
//	flock .lake/lockfile lake build
//
// A new workspace has no build cache. In a workspace without a .lake
// directory, the first command you run through yah's Bash tool that
// contains "lake build" prepares one from what the project directory
// has: .lake/packages becomes a symlink to the project directory's
// packages, and .lake/build is copied in full while the lock is held.
// If the project directory has neither, nothing is prepared. See
// [PrepareWorkspaceLake].
//
// When a subagent returns, the .lake directory of its workspace is
// removed. See [CleanupWorkspaceLake].
//
// # Enrollment and local state
//
// A sandbox replicates only after you enroll it:
//
//	yah fs init
//
// Each root must be absent or empty. On the first sync, a differing
// local policy or shared Claude file is kept and uploaded rather than replaced.
// Enrollment is bound to the sandbox's network identity, and `yahd`
// begins replicating at its next start. See [Init].
//
// The sandbox's records are in ~/.yfs/state.json, guarded by
// ~/.yfs/lock. A [Replica] has one owner. [Open] returns
// [ErrNotEnrolled] for a home that has not been enrolled. [Replica.Run]
// replicates unmanaged files and resets project directories until its
// context ends; [Replica.Sync] makes one pass over unmanaged files
// only.
package yfs
