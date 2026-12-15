# 0109. The agent's memory headroom

- Status: Accepted. Amends [ADR 0060](0060-what-an-idle-agent-keeps-in-memory.md), where an agent on its own collects at `GOGC=50` and the cap on its CPUs is left for a decision of its own. [ADR 0112](0112-sealed-backups-to-sftp.md) sets a temporary target during an exclusive standalone SFTP fetch.
- Date: 2026-11-25

## Context

The PRD holds an agent under 40 MB of RSS, and `scripts/budgets.sh` warns from 30 MB ([ADR 0018](0018-keep-the-budgets-in-rss.md)). `make transfers-load` holds an agent to the same 40 MB while files and Docker archives upload and download. By 2d9779ec3 the agent had run out of room: on the machine with 16 CPUs that measured this, `make transfers-load` failed in 3 of 5 runs, peaking at 39.8 to 41.7 MB, and `make budgets` read an idle agent at 35.8 MB. A pull request that added one more feature failed the gate, and more are on the way.

Measured on main at 2d9779ec3, as the two scripts measure: an idle agent sampled after 180 s, and the most a transfer run's agent ever held (VmHWM).

| An idle agent, 33.9 MB with no tasks | MB | What it is |
| --- | ---: | --- |
| Pages of the binary | 21.3 | Of 24.0 MB of code and tables. The kernel maps 64 KB around each page a process touches, and over 3 minutes the collector's scans of each goroutine's stack touch nearly every 64 KB of the tables it reads: 2.57 of 2.70 MB of pctab and 3.46 of 3.79 MB of `_func`. What's resident follows the binary's size, not how much of it runs. |
| The Go heap | 10.3 | 4.0 MB live, 2.1 MB of it protobuf's descriptors and coders, built the first time a message goes over the stream. |
| The runtime's own, for each CPU | 3.1 | 0.8 MB with 4 CPUs. |
| Stacks | 1.5 | 0.9 MB with 4 CPUs. |

- **The agent's own code grew, spread across its packages.** Since ADR 0093, `internal/agent` grew by 429 KB of code, `agent/panels` by 139 KB, `resource/dockerdaemon` by 114 KB and `resource/container` by 107 KB, and x/crypto/ssh came in at 56 KB. No package the agent links goes unused, and nothing large that it links never runs.
- **What a transfer added was garbage, not what's live.** During four uploads, the live heap stayed near idle, and the collector ran about ten times a second. In 13 s, connect's reader made 45 MB of garbage: it reads each message into a `bytes.Buffer` from a pool, which starts at 512 bytes and doubles until a 128 KiB part fits, from a pool each call makes anew and each collection empties. #883's part buffer then copied each part out of it.
- **A download held a MiB before it sent a byte.** It reads a file's first MiB to tell what it holds, as a read does, so four downloads at once held 4 MiB, though a binary file shows what it is in its first bytes.

Tried, and not done, as they moved nothing:

- **`madvise(MADV_RANDOM)` on a cached binary.** On Linux 6.8, 134 touches of the cached file mapped 8,576 KB with or without the hint. The pageout change below uses the hint for faults on cold pages.
- **`debug.FreeOSMemory` every 10 or 30 s at idle.** An idle agent read 32.9 and 33.2 MB against 32.7 MB without it, as ADR 0060 found of one call.
- **Connect's reader sized to each message,** in a copy of connect. It lowered the peak 0.7 MB, but connect has no option for it, and reading the stream directly, as below, does more.

## Decision

- **An agent on its own runs Go code on at most 4 CPUs** (`agentCPUs`, `runOnAgentCPUs` in `internal/cli`). Go keeps memory for each CPU it may run on, and an idle agent's goroutines wake on any of them. An agent's work waits on the network, the disk and Docker more than on the CPU: four uploads and four downloads at once took as long on 4 as on 16. A `GOMAXPROCS` in the environment stays as the operator set it. A server of 4 CPUs or fewer, or a container limited to them, keeps Go's own count, which follows the container's limit as it changes. The control server's own agent shares its process with the control plane, and is left as it is, as with `GOGC` (ADR 0060).
- **An agent on its own collects at `GOGC=25`** (`agentGC`), where ADR 0060 set 50. Its heap grows to a quarter past what's live, as transfers already ran (`transferGC`, ADR 0045). An idle agent collects every 5 s or so in place of every 15 s (9 collections from 60 to 196 s against 26), each of a heap of about 5 MB, which is a few hundredths of a percent of a CPU. ADR 0093 left this out while the agent was under the warning line, as a choice of CPU against memory; it's over it now. A `GOGC` in the environment still stays as the operator set it.
- **An upload's parts are read from the connection into the one buffer its stream keeps.** `enroll.Transfers.ReceiveParts` calls ReceiveFile as gRPC does, without gzip, and reads each message's 5-byte prefix and then its bytes straight into a buffer the size of a part. A message of only `data`, which is what the control plane sends, is read in place; anything else reads as proto reads it. A part over 1 MiB is refused unread. How the stream ended comes from its trailers, as the same `*connect.Error`, with the code and the message the control plane sent, that connect's client gives. Downloads, and every other call, stay on connect.
- **A journal's line is decoded once, into the fields a line is made of.** `parseJournal` decoded each line of journalctl's JSON into a map of every field, then each field again. At `GOGC=25`, two follows of a flooding journal took 103 and 104% of a CPU, past `make logs-load`'s limit of 100. Decoded into a struct, with a field that has nothing escaped taken as it is, a line takes 2.0 µs and 9 allocations where it took 4.7 µs and 25, and the follows take 79 and 82%. A test holds it to the map's reading over text, bytes, escapes, nulls and what isn't either.
- **A download reads its first MiB only when its first part doesn't already show a binary file.** What a read refuses in a text file's first MiB still stops a download before any byte goes. A binary file goes by `keyScan` from its first part on, as a file past its first MiB did: a key in a binary file still never goes, but the parts before it may.

## Consequences

Measured as the scripts measure, on the machine with 16 CPUs, with other work running on it throughout (a load of 8 to 22). The two builds ran side by side, alternating: `make budgets` with main's build as its baseline, and five runs of `make transfers-load` of each. The figures are medians, with the runs' range.

| | main at 2d9779ec3 | This |
| --- | ---: | ---: |
| `make budgets`, an idle agent | 35.6 MB (34.7 to 36.0) | 32.2 MB (32.1 to 32.4) |
| Of that, anonymous | 14.5 MB | 11.0 MB |
| `make transfers-load`, the most an agent held | 40.3 MB (40.0 to 40.4), 4 of 5 failed | 38.1 MB (37.6 to 38.3) |
| Settled, at 30 s | 34.2 MB | 32.4 MB |
| Four uploads of 512 MiB | 38.1 MB | 33.6 MB |
| Four downloads of 512 MiB | 38.4 MB | 35.6 MB |
| Four 1 MiB previews | 38.7 MB | 37.6 MB |
| Four artifact uploads | 39.4 MB | 37.0 MB |
| Mixed artifact transfers with a retry | 40.3 MB | 38.1 MB |

Rebased onto b6c16ca6a, which added one more feature to the agent, the same holds: an idle agent at 32.6 MB against main's 35.6 MB, and a transfer's peak at 37.4, 38.2 and 38.4 MB against main's 40.3, 40.9 and 41.0 MB, all three of which failed.

Each change, measured on its own against the build before it:

| Change | An idle agent | A transfer's peak |
| --- | ---: | ---: |
| 4 CPUs | −1.5 MB | −2 MB |
| `GOGC=25` | −0.9 MB | none |
| Parts read in place | none | −0.7 MB at the peak, −1.5 MB for four uploads (measured as connect's reader sized to each part, which does less) |
| A download's head | none | not measured on its own: four downloads peaked at 35.6 MB with it, and at 36.8 to 37.8 MB on 4 CPUs without it |

- **`make logs-load` passes, where main failed it here:** with 20 followers of a flood, the agent held 36.1 and 36.2 MB at most, where main's held 40.7 MB and failed. Two follows of a flooding journal took 79 and 82% of a CPU, under its limit of 100; at `GOGC=50` they took 95%, and 20 followers held 40.0 and 40.1 MB.
- **The gate passes with about 2 MB to spare** on a machine of 16 CPUs, where it failed 4 times in 5. On a CI runner, with 4 CPUs, the cap changes nothing, and the rest holds.
- **An idle agent is 3.3 MB lower on 16 CPUs,** and about 0.9 MB on a server of 4 or fewer, where only `GOGC=25` applies. It's still over the warning line here, at 32.2 MB. Under 30 MB needs a smaller binary: 21 MB of an idle agent is its pages, and they grow with every feature's code.
- **Four uploads and four downloads at once took as long on 4 CPUs as on 16:** 5 to 7 s and 4 s, against 5 to 6 s and 4 s. Four artifact uploads, which hash every byte, took 9 to 12 s against 6 to 12 s, in runs as noisy as the machine.
- What would make it smaller, left for decisions of their own:
  - **Fewer sorts of struct slices.** `slices.SortFunc` on 24 struct types instantiates pdqsort 24 times, about 350 KB of code. Sorting pointers, or with `sort.Slice`, shares one. About 0.4 MB of pages.
  - **Fewer of the public API's files in the agent's protocol.** The agent links 23 of its files, `change.proto` the largest. Each message keeps four methods and its type, and each file's descriptor is unmarshalled in full the first time one of its messages goes over the stream.
  - **A preview over a transfer's stream.** Four 1 MiB previews at once each hold their bytes, and the main stream marshals each again, about 1 MB at the peak.
- An agent on a server of more than 4 CPUs runs at most 4 of its goroutines at once. A backup sealed while three transfers run shares 4 CPUs with them, and may take longer on a large server than it did. `GOMAXPROCS` in the environment of the installed service lifts it.

## Follow-up on main at 43a4a2cc1

An uninstrumented run reached 39.5 MB during mixed artifact transfers and 39.6 MB by the final archive check. A heap profile during mixed transfers attributed 2.26 MiB to protobuf descriptors and their strings, and about 0.25 MiB to the two HTTP/2 frame readers. Counters in the diagnostic build recorded about 19.5 MB of allocations for 2 GiB of mixed artifact traffic, or at most 0.0091 allocated bytes per payload byte including profiler overhead. The peak had both resident binary pages and live or recently allocated transfer memory.

File and artifact traffic use separate HTTP/2 connections. Files use their original 256 KiB stream and 1 MiB connection windows. Artifacts use their original 144 KiB stream and 432 KiB connection windows. Three stalled file uploads could fill the 432 KiB window on a shared connection and block an image or database import. Separate windows let an artifact receive proceed while a file waits on disk.

New file and artifact payloads use 31 KiB frames. The receivers still accept older 128 KiB payloads. Both transfer connections cap HTTP/2 read frames at 16 KiB independently of gRPC message sizing. Downloads reuse the generated Connect sender and their protobuf part requests.

In successive pilots, changing to 31 KiB payloads lowered the whole-run reading from 39.6 to 38.7 MB. Sharing the connection left the pilot whole-run peak at 38.7 MB and lowered artifact downloads from 38.6 to 38.3 MB. Capping the HTTP/2 frame reader and reusing send state lowered artifact uploads from 37.2 to 36.6 MB and the whole run to 38.6 MB. Streaming previews reduced the preview phase by 0.6 MB. Late artifact phases continued to set the whole-run peak, so previews keep their existing route.

| Initial alternating runs | Whole-run peaks | Median |
| --- | --- | ---: |
| Main | 39.6, 39.3, 38.9 MB | 39.3 MB |
| Transfer changes with a shared connection | 38.7, 38.7, 38.5 MB | 38.7 MB |

The original follow-up gate called for a 1.5 MB median reduction and a peak of 38.5 MB or less in each run. The measured reduction was 0.6 MB and two runs peaked at 38.7 MB, so the original gate was missed.

The initial version was accepted for a 0.6 MB reduction in median transfer peak and a 0.4 MB reduction in median idle RSS (34.3 MB versus 34.7 MB). Both builds reached 47.6 MB in the log search load and 37.8 MiB in the forwarding load.

| Alternating runs after restoring separate connections | Whole-run peaks | Median |
| --- | --- | ---: |
| Main | 39.4, 38.9, 39.3 MB | 39.3 MB |
| Transfer changes with separate connections | 38.8, 38.5, 38.6 MB | 38.6 MB |

The restored connections meet the follow-up gate of a median at or below 38.9 MB and below main's median. The measured reduction is 0.7 MB. The regression test leaves a file upload unread while an artifact is received and committed over its own HTTP/2 connection.

## Reclaiming executable pages

On Linux, standalone startup explicitly enables executable pageout for the process. The agent asks the kernel to page out file-backed executable pages ten seconds after startup and when the existing transfer settle timer fires. The calls share a five-second minimum interval. The agent matches private, read-only mappings in `/proc/self/maps` by the executable's device and inode. It checks `smaps` for anonymous pages before using `MADV_PAGEOUT`. This excludes private copy-on-write pages and lets Linux manage writeback for pages dirty from a recent executable write. If the kernel or a syscall filter refuses `MADV_PAGEOUT`, the agent stops making pageout attempts.

Before pageout, the agent requests `MADV_RANDOM` on the executable's read-only data mappings (#996). A fault on cold data then reads without readahead, keeping unused neighboring pages out of the file cache. The kernel can still map neighboring pages already in cache. Instruction mappings keep readahead so a transfer can fault in nearby code together.

Pageout once skipped a mapping whose page-cache pages were dirty. Every install and upgrade starts the agent on a freshly written binary, so on a new install, and on CI, which builds the binary just before measuring, the agent kept about 23 MB of executable pages resident for its whole run. That was most of the 20-follower peak in `make logs-load` (#985): with freshly written binaries of both builds, main peaked at 40.2 and 40.3 MB against the 40 MB limit, and skipping only anonymous pages brought it to 32.4 and 31.8 MB, with executable memory falling from 23 to 5 MB at the ten-second pass. Linux writes the dirty pages back as part of paging them out, and the file doesn't change. A binary on tmpfs has no file to write back to, so on a host with swap its code goes to swap at startup instead; nothing is lost, and faults bring it back. Smaller Docker log buffers and one shared log encoder save under 1 MB more.

On Linux 6.8, five paired idle samples at 180 seconds put the standalone median at 29.9 MB with pageout and 34.5 MB on headroom-2. Anonymous RSS was 11.8 and 11.9 MB respectively. The full builds with their embedded agents measured 101.4 and 101.9 MB.

Three alternating `make transfers-load` pairs peaked at 35.83, 35.77 and 39.10 MB with pageout, and 38.76, 38.90 and 38.66 MB on headroom-2. The median was 2.93 MB lower with pageout. Savings varied with when the transfers settled and when later work touched those pages again. The median process CPU time was 49.57 s versus 48.64 s, and median fault counts were 374 major and 9,521 minor versus zero major and 8,803 minor.

In two follow-up forwarding pairs, total agent CPU was 6.67 and 9.61 s with pageout, versus 6.33 and 8.66 s on headroom-2. About 180 of the roughly 190 major faults occurred before the 16 measured connections opened, with the first burst at the ten-second startup timer. A second comparison used the same build with the startup timer removed. That eliminated major faults and raised the peak by 4.8 to 5.1 MB. During forwarding, the measured CPU difference with the timer on was −4 and +44 ms per connection across those two pairs. All runs took 21 to 22 seconds to forward the requests.

[SFTP backups](0112-sealed-backups-to-sftp.md) also request pageout when the standalone agent finishes sending or fetching an archive, before it releases transfer admission. The same five-second limit applies. In three alternating pairs, both SFTP phases topped out at 36.0 MB. Whole-run peaks were 36.0, 35.7 and 35.8 MB with SFTP, and 35.9, 35.9 and 36.3 MB on the pageout baseline.

Fleet transfers (an image publication or pull between servers, and each step of a volume move) hold pageout off while they run, so paging out never takes code a transfer is still running (#996). Three seconds after the last one ends, unless another has started since, the agent pages out what they ran, under the same five-second limit.

## Startup readahead and Docker stream scratch

The standalone agent keeps instruction readahead during startup. It runs the existing executable pageout pass before starting services and again after ten seconds. The original random-read hint on instructions plus extra file-cache eviction lowered the native container gate from 35.3 to 28.5 MiB in review. It added roughly 1,000 major faults before connect.

The slow-storage experiment used the 500-container fixture and verified an empty cache for each executable before launch. The runner had no delegated block I/O controller. A userspace simulation paced the agent up to connect at 2 MB/s of observed read I/O plus 5 ms per observed major fault. The container gate values use MiB.

| Startup behavior | Time to connect (s) | Container gate peak (MiB) |
| --- | ---: | ---: |
| Main at `2dcead7fe`, existing pageout | 42.2, 43.3 | 33.2, 33.7 |
| Random-read hint on instructions plus whole-file eviction | 45.2, 44.6 | 33.0, 32.8 |
| Normal instruction readahead plus whole-file eviction | 44.9, 44.4 | 34.0, 33.8 |
| Normal instruction readahead plus read-only data eviction | 43.7, 43.9 | 33.1, 33.3 |
| Instruction hint limited to 250 ms plus whole-file eviction | 44.0, 44.4 | 33.2, 33.9 |
| Existing pageout plus Docker stream scratch reuse | 42.8, 43.9 | 33.9, 34.0 |

The extra eviction options added 1.0 to 2.2 seconds at the median compared with main. Direct RSS samples showed little container improvement under the simulation. The 250 ms limit reached a 28.8 MiB gate peak and connected in 0.15 s in one cold run on native storage. It added 1.46 s at the median in the slow-storage simulation and remains a measured option. The selected build keeps instruction readahead during startup and had fewer major faults before connect in both runs.

The eviction trials used `FADV_DONTNEED`, which reaches the binary's shared page cache, including other processes that run the same file. Linux skips pages still mapped or dirty. Other processes can fault evicted pages back transparently.

Docker's demultiplexer reuses up to 32 KiB of scratch space for the life of an attached stream. Writers with `ReadFrom` still read from a frame-limited reader. A 128-frame allocation test went from 387 allocations to six. In the transfer profile, the old per-frame copying accounted for roughly 512 MB of allocations while staging a 512 MiB backup.

The whole-run transfer peak is unchanged within run-to-run variation, and the 30 MB target stays open. Median agent CPU time for the SFTP send stage fell from 7.53 to 6.56 seconds in the three original combined runs.

## Transfer load on main at `2d75fcf67`

Main's median transfer peak was 33.7 MB here (33.4 to 34.0 MB over three runs), and one CI run on December 13 reached 40.6 MB. Startup already touches about 22 MB of file-backed executable pages, most of its RSS at the peak.

Tunnel discovery reuses one 4 KiB process-stat buffer and parses through the start-time field. A 160-process scan allocated 51 KB, down from 769 KB. Reusing the backup download's data message cut a 16 MiB fixture from 111 KB to 35 KB and from 551 to 23 allocations per copy.

Five alternating pairs on Linux 6.8 with Go 1.27.3 ran four 512 MiB uploads then four downloads. Main's median combined wall time was 18.99 s (12.05 to 25.99), and the candidate with a 16 KiB frame cap on the main stream took 14.53 s (11.92 to 22.75). Median agent CPU was 18.10 s (18.01 to 19.50) and 18.31 s (18.06 to 21.83). The candidate used more CPU in four pairs, so the additional cap was dropped.

Executable reclamation trials also missed the target. Syncing the binary forced writeback before startup faulted pages back in and peaked at 35.5 MB. Dropping mappings before services started peaked at 34.3 MB. Dropping instruction mappings after transfers while keeping the file cache peaked at 34.1 MB. Linux can map cached neighbors back in on a fault. Startup-only trials using a 250 ms random-read hint, dropping instruction mappings with `MADV_DONTNEED`, and skipping early instruction pageout peaked at 35.3, 36.5 and 37.8 MB RSS respectively, against 34.9 MB in the sampled baseline.

On `42d6ae389`, two full transfer runs with the allocation changes peaked at 34.6 and 33.3 MB.

## Executable pages during artifact transfers

On the hosted runner for #1207, each `MADV_PAGEOUT` call succeeded. The agent's file-backed RSS rose from 8.78 to 16.12 MB through artifact upload, Seal, load, export, and download. Go heap in-use stayed close to 12 MB. Those operations fault in executable pages, and the brief gaps between them leave no time for the transfer settle timer to reclaim them. The first reclaim after the artifact phases ran once the final transfers had settled.

The follow-up hosted run with a two-second idle delay peaked at 35.5 MB. Its file-backed RSS still rose from 8.88 to 15.35 MB through the artifact phases. There was no reclaim between those phases, where the earlier runs had crossed 40 MB.

Artifact uploads, downloads, Seal, image load, and export share file transfer admission. When that lane goes idle after artifact work, the agent waits 100 ms before asking Linux to reclaim executable pages. More work restarts the wait. The five-second pageout rate limit still applies, and an artifact request deferred by it retries when it is due. File previews and other ordinary file work use the two-second settle timer. The Go heap also settles on that timer.

With Go 1.27.3 on Linux 6.8, three four-CPU `make transfers-load` runs per delay gave these medians. The wall time, agent CPU time, and faults cover the standalone artifact phases. VmHWM includes the earlier transfer phases.

| Artifact idle delay | VmHWM (MB) | RssFile at artifact cleanup (MB) | Wall time (s) | Agent CPU (s) | Agent major faults |
| --- | ---: | ---: | ---: | ---: | ---: |
| 100 ms | 33.6 | 10.98 | 29.7 | 20.30 | 3,984 |
| 2 s | 33.9 | 15.90 | 31.6 | 18.52 | 755 |
| 10 s | 34.2 | 15.83 | 36.3 | 18.86 | 773 |

The 2 s runs peaked at 33.8 to 34.2 MB against the 40 MB gate. At three seconds after artifact cleanup, one matched round sampled 9.33 MB of RssFile with 2 s and 16.22 MB with 10 s. The 10 s build still held 16.22 MB at six seconds. The 100 ms delay reclaimed more often during artifact work and incurred about five times the major faults of 2 s. `make budgets` measured 24.7 MB idle RSS with 2 s and 24.6 MB with 100 ms after 180 seconds.

In three bursts per build of twenty 64 KiB file previews spaced 300 ms apart, every burst finished before the one reclaim pass of its two executable mappings. The ordinary preview path uses the two-second idle delay in all three builds. There was at most one major fault while requests were arriving in any burst.

The host had no writable cgroup block I/O limit. In separate artifact-only runs with the same 512 MiB payload, a userspace sampler queued 5 ms of agent pause per observed major fault. The 100 ms build received 27.1 s of pauses, and its artifact phases took 53.0 s. The 2 s and 10 s builds received zero pauses in these runs and took 22.8 and 27.2 s. The 10 s run reached 38.0 MB, and the 2 s run reached 35.5 MB. The full transfer runs above include file and SFTP activity before the artifact phases. These pauses model a cost for faults, and results on slow storage remain unmeasured.

Three follow-up transfer runs with the split policy peaked at 34.2 to 37.4 MB. The peaks occurred before the artifact phases. Compared with the two-second build, median RssFile fell from 15.72 to 2.07 MB after artifact downloads, from 15.90 to 5.28 MB after the overlapping upload and Seal, and from 15.90 to 10.87 MB at artifact cleanup. Median artifact wall time was 30.2 s and agent CPU time was 18.36 s, against 31.6 s and 18.52 s with 2 s. Median artifact major faults rose from 755 to 4,062. The earlier reclaim therefore applies to artifact work where it lowers resident memory between stages.

The matched preview check warmed each process with one preview, then counted twenty more previews at 300 ms intervals. In three bursts per build, the two-second and split builds both recorded zero major faults during the measured previews. Each produced one reclaim pass after the burst. Median idle RSS at 180 seconds was 24.4 MB with the split and 24.6 MB with 2 s.
