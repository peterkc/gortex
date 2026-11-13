# Storage upgrade data policy

This guide describes authored-data policy for the storage upgrade. It does not
provide a real-data migration procedure. Migration on real data needs a separate
approved run and a backup.

## Selected authored database

The daemon owns one separate Pebble database at `<DataDir>/authored/db`.
The native database lock stays held until record users and the accounting importer
have stopped and the database has closed. Graph rebuild, rollback and removal do
not delete authored records. Accounting producers outside the daemon publish
queued drops; they do not open this database.

A closed, versioned `selection.json` under `<DataDir>/authored` names the selected
canonical path, initialization ID and database identity. Fresh initialization
syncs the database identity before it publishes and syncs this record. Missing or
invalid selection, a wrong identity and a missing or corrupt selected database
refuse access. They never create an empty replacement or restore SQLite data.
Legacy SQLite without a complete migration selection requires `storage migrate`
or the compatibility release; startup does not import it.

Fresh selection has an empty migrated-catalog list. Until the migration command
supplies catalog identity validation, a record that names any catalog refuses with
`migrated selection not supported yet`. This guide is not a real-data cutover
procedure. **After new authored writes reach Pebble, a rollback to SQLite cannot
preserve those writes.**

Authored metadata uses a WAL-enabled, synced batch. Drop publication has a
separate durability policy: **Match today: write, checksum, rename, no syncs.**
Process exit preserves a published drop; power loss can lose the newest drops.
The daemon imports a group and its lifetime replay markers in one synced metadata
batch. An uncertain commit blocks further import until close and reopen reconcile
it. Reports read committed data through the matching daemon or a private native
`ReadOnly` open. They do not flush writer buffers, import drops or reset data.


## Central notebooks

Notebook records live centrally under the user data directory. Each canonical
repository root has a separate namespace. Equal notebook IDs in different
repositories do not overwrite each other. A repository alias or symlink selects
the same namespace. Graph removal and re-adding do not delete notebook records.

The daemon uses the request's repository, not its synthetic notebook-cache
path. A request that spans several repositories must use a repository working
directory. A missing or ambiguous request root does not select the daemon's
working directory.

New notebook writes do not create a repository-local authored database or write
Markdown into the repository. Existing `.gortex/notebook/*.md` files are explicit
`storage migrate` sources only. Supply source roots for untracked or embedded-only
repositories too. The tracked-repository list is not a complete source inventory.
Startup, reports and notebook construction import nothing. The migration adapters
read source bytes without renaming or changing them. Unsupported fields, invalid
metadata and conflicting identities or revisions refuse preparation instead of
silently dropping data.

Workspace memories and user-global memories remain separate namespaces. Equal
IDs do not merge across those partitions.

## Savings reset and pending observations

Reset clears committed savings and this process's buffered savings. It does not
drain, discard, rewrite or epoch-filter another process's pending drops or
buffered observations. An older, not-yet-imported observation can therefore
appear after reset. This is a known compatibility limit retained from SQLite,
not a guarantee that reset removes every observation produced before it.

Migration/import marks and imported drop ID/checksum marks survive reset and drop
file deletion. Republishing an already imported logical drop does not count it
again, before or after reset or restart. A new logical drop can still be imported.
The lifetime markers grow with the number of imported drops; reset does not prune
them. Reset does not clear CLI receipt history.

The delayed-observation resurrection defect needs a separate fix. This storage
upgrade deliberately does not change its policy.
