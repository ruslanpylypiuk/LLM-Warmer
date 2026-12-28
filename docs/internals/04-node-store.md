# 4. The node store

At the end of this page you know how model files are laid out on a node's disk, how a file gets from the network to a verified blob, why a crash at any moment leaves the store usable, which locks keep a mount, a fetch and a removal from colliding, and how the agent's disk floor relates to placement's reserve.

The node store is one directory on each node, `/mnt/nvme/modelwarm` by default. The agent is the only program that writes to it. All the code is in [internal/store](../../internal/store/store.go). The package does not import any Kubernetes library, so you can read and test it without a cluster.

## The layout

```
blobs/sha256/<2 hex>/<hex>       one file's verified content, read-only
revisions/hf-c30245698e321974/
    config.json                  a hardlink to a blob
    <every other file>           a hardlink to a blob
    .complete                    written last
tmp/sha256-<hex>/
    data-67108864                a blob being fetched
    0.done  1.done               the chunks that are safely on disk
.lock                            held by the one agent that owns the store
```

**Content addressing.** A blob's file name is its checksum. Two revisions that contain the same file share one blob, so the bytes are on disk once. The store can always tell whether it already has a file by looking for its name.

**Hardlinks.** A hardlink is a second directory entry for the same file. It takes no extra space. A revision directory holds the model's real file names, each a hardlink to a blob. The engine sees an ordinary directory tree. The store uses the file system's link count for cleanup. A blob with no link from a revision is garbage.

Hardlinks and renames work only inside one file system. The store checks at startup that `blobs`, `revisions` and `tmp` are on the same one and refuses to open otherwise.

## From the network to a blob

`Ensure` in [ensure.go](../../internal/store/ensure.go) makes one revision complete. It takes the manifest and a source to read from. For each file in the manifest it runs these steps.

```mermaid
flowchart TD
    A[File in the manifest] --> B{Blob on disk?}
    B -- yes --> F[Hardlink into the revision]
    B -- no --> C[Preallocate a data file in tmp]
    C --> D[Fetch chunks, sync each, mark each done]
    D --> E{Checksum matches?}
    E -- no --> X[Delete the partial and fail]
    E -- yes --> G[Rename into blobs, set read-only]
    G --> F
    F --> H[After the last file, write the completion marker]
```

**Preallocation.** Before the first byte arrives, the store reserves the file's full size on disk with `fallocate`. A fetch therefore cannot run out of space halfway through a file. The store checks the disk floor at this moment.

**Ranged writes.** The store splits a file into chunks of 64 MiB. For each chunk it asks the source for that byte range and writes the bytes at their offset in the data file. The Hugging Face source asks `/resolve/` once per file and reads the other chunks from the signed address that the Hub redirects to. Several chunks are in flight at once. The agent has 8 read slots by default, shared by every revision the node is fetching, so more revisions do not mean more load on the source.

**Chunk markers.** When a chunk's bytes are written, the store calls `fsync` on the data file and then creates an empty file named `<index>.done`. A marker may exist only when the bytes under it are durable. After a crash, a marker over zeros would be a silent hole in a model file.

**One checksum pass.** When every chunk is done, the store reads the data file once from start to end and computes its checksum. The chunks arrived out of order, so the file cannot be hashed while it downloads. If the checksum equals the one in the manifest, the store renames the data file into `blobs` and makes it read-only. If not, it deletes the partial download and reports a failure. No path leads an unverified file into `blobs`.

**The completion marker.** When every file is linked, the store syncs the directories and writes `revisions/<revision>/.complete`. The marker holds the checksum of the whole manifest. It is written to a temporary name and renamed into place, so it is either absent or whole. A revision without the marker does not exist as far as the rest of the agent is concerned. `Path` returns an error for it and the CSI server refuses to mount it.

`Ensure` starts by reading the marker. If the marker matches the manifest, it returns at once. If the revision is to change, `Ensure` removes the marker first and syncs. The marker never vouches for a tree that is being modified.

## Crash recovery

The store keeps no database and no in-memory state that matters. Disk is the only source of truth. Each operation looks at the disk and derives what is left to do. Running an operation again after a crash finishes the work.

| The agent died while | What is on disk | What happens next |
|---|---|---|
| Fetching a chunk | A data file, some `.done` markers | The next `Ensure` fetches only the chunks without a marker |
| Hashing or renaming a blob | A full data file in `tmp`, or a blob in `blobs` | The blob is found or hashed again. A leftover `tmp` directory of a committed blob is swept at startup |
| Linking files | Some hardlinks, no `.complete` | The revision is incomplete. `Ensure` adds the missing links and writes the marker |
| Removing a revision | The directory under `tmp`, with a name that starts with `trash-` | Startup deletes the trash and the blobs that lost their last link |

Removal renames the revision directory into `tmp` first and syncs, and only then deletes files. The marker therefore never sits over a half-deleted tree.

This property is tested by killing a real process. [crash_test.go](../../internal/store/crash_test.go) starts a child process that fetches and removes two revisions in a loop, and kills it at a random moment. It does this at least 60 times, and goes on until every kind of leftover has occurred. After each kill it checks two things on the disk. Every blob matches its checksum, and every revision with a marker has exactly the right files.

One thing the store does not detect is a blob that goes bad on disk after it was verified. [Architecture, section 6](../ARCHITECTURE.md#6-failure-modes) lists this as a known gap.

## Locks

Three kinds of work touch a revision on a node. The agent's reconciler fetches and removes revisions. The CSI server mounts them. The warmer reads them. They coordinate through locks inside the store, in [keyed.go](../../internal/store/keyed.go).

- **The revision lock.** There is one per revision name. `Ensure` holds it for the whole fetch. `Remove` holds it while it deletes. The CSI server takes it around a mount. So a mount that arrives during a fetch waits for the fetch, and a mount and a removal of the same revision never interleave.
- **The digest lock.** There is one per blob. `Ensure` holds it from the moment it looks for a blob until the hardlink exists. Two revisions that share a file fetch it once. Garbage collection takes the same lock before it deletes a blob, so it cannot delete a blob between its commit and its first link.
- **The allocation lock.** It covers the floor check and the preallocation that follows. Two files that each fit alone cannot both start and pass the floor together.
- **The root lock.** The file `.lock` is held with `flock` for as long as the agent runs. A second agent on the same directory fails to start.

Removal needs one more guard. The reconciler decides to remove a revision when it sees that no pod mounts it. A pod could mount it a moment later. So `Remove` takes a function, runs it under the revision lock, and stops if the function reports a mount. The agent passes a function that reads the mount table again. A revision that is removed from the `NodeCache` while a pod uses it stays on disk, and its status message says so.

The warmer fits the same scheme. The CSI server calls it while it holds the revision lock, and the warmer marks the revision as held before the call returns. Running readers count as users of the revision, so the files cannot be deleted from under a reader.

## The disk floor and placement's reserve

Two limits keep a disk from filling up. They are set at different places.

| Limit | Default | Enforced by | Purpose |
|---|---|---|---|
| Reserve | 20% of the file system | Placement, in the controller | Do not give a node a revision that does not fit beside the reserve |
| Floor | 15% of the file system | The store, on the node | Do not start a file that would take free space below the floor |

Placement works from numbers the agent reported earlier. They can be stale, another program can write to the same disk, and a person can edit a `NodeCache` by hand. The floor is the agent's own check for those cases. The agent's reconciler applies it before a fetch starts. It compares the bytes the revision still needs with the free space above the floor, after it subtracts what running fetches will take. If the revision does not fit, its phase is `Failed` with a message that starts with `waiting for disk space`, and the agent tries again when space returns. The store applies the floor again at each file.

The floor must be lower than the reserve. If it were higher, the agent would refuse revisions that placement added. The chart fails to render when the floor is not below the reserve, unless the floor is 0, which turns it off. The default of 15% equals the kubelet's default eviction threshold for its image file system, so a store on a shared disk does not push the node into disk pressure.

Next: [5. The compile cache](05-compile-cache.md) covers the second thing ModelWarm keeps on the node.
