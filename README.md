# Norftech HD2 Patch Exporter

Takes game files out of archived Helldivers 2 builds and writes them into a small archive in the game's
own format: `<archive>.patch_N` plus `<archive>.patch_N.stream` and `<archive>.patch_N.gpu_resources`.
Use it to bring cut or older content into a patch for your own game, or to make a small folder that
Filediver opens as a game folder, showing the models the way their own build had them.

- Reads a **game version archive** made by [BuildArchiver](https://github.com/IveConqueredAllTheChippy/Norftech-HD2-Archive)
  (every archived build, read straight from its chunk store) or a **game data folder**.
- Follows what a file uses: a unit's bones, state machine, geometry group and materials; a material's base
  material and textures; a state machine's animations. Files sharing a unit's name (physics, ragdoll, IK
  skeleton...) come along too.
- Can leave out everything the target build already has, so a patch only **adds** files and never replaces
  the game's own shared files (base shaders, dummy textures) with old copies.
- Runs on its own from a command line, or as an add-on of the HD2 tools fork of Filediver
  (Tools > Patch Exporter).

It only reads files and writes files. It never starts, attaches to or talks to the game, and it refuses to
write into a game install: copying a patch into your game is up to you. Patches made with it are for your
own copy of the game.

## Install
Download `patch-exporter-windows.zip` (or `-linux.zip`) from the releases and unzip it anywhere. In
Filediver (HD2 tools fork) the Extensions window can download it for you; it also finds
`patch-exporter.exe` placed next to `filediver-gui.exe`.

## Command line
```
patch-exporter builds  -source STORE
patch-exporter find    -source STORE -build 2024-02-08 -match colony_rover -type unit
patch-exporter deps    -source STORE -build 2024-02-08 -files unit:0x7b4ef100dd15330e
patch-exporter export  -source STORE -build 2024-02-08 -files unit:0x7b4ef100dd15330e -lean newest -out OUTDIR -patch 1
patch-exporter inspect OUTDIR/9ba626afa44a3aa3.patch_1
patch-exporter verify  OUTDIR/9ba626afa44a3aa3.patch_1 -source STORE -build 2024-02-08
```
`STORE` is the game version archive folder (the one holding `builds.json`, `index`, `chunks`). A game
folder or its `data` folder works as well (then leave out `-build`).

### Choosing files
`-files a,b,c` and/or `-list FILE` (one entry per line, `#` comments, `-` reads standard input):

| entry | means |
|---|---|
| `unit:0x7b4ef100dd15330e` | type + name hash |
| `unit:content/fac_super_earth/vehicles/colony_rover/colony_rover` | type + file name |
| `0x7b4ef100dd15330e` | every type with that name hash |
| `0x7b4e...330e.0xe0a4...453f` | name.type, both as hashes (Filediver's file id order) |
| `... @2024-02-08` | take this entry from that build (in a list: a separate field) |

`-build` takes one build or several, comma separated: each file comes from the first listed build that has
it, and what it uses comes from the same build. `newest` is the newest main-branch build. An entry with
`@BUILD` ignores the list and uses its own build.

### Options for `export` (and `deps`)
| flag | default | |
|---|---|---|
| `-deps` | `full` | `none` (only the files), `direct` (plus what they use), `full` (all the way down) |
| `-same-name` | on | with a unit, also take the files that share its name |
| `-lean BUILD` | | the build the patch is for: leave out dependencies it already has (the files you picked always go in) |
| `-lean-same-only` | off | with `-lean`, leave out only byte-identical dependencies; changed ones replace the game's copies |
| `-out DIR` | | output folder; refused when it is inside a game install |
| `-archive` | `9ba626afa44a3aa3` | the archive the patch is named after (hash or name) |
| `-patch N` | `0` | patch number; a higher number wins when two patches change the same file |
| `-loose` | off | write a viewing folder instead of a patch: `OUT\data\9ba626afa44a3aa3` (+ `.stream`, `.gpu_resources`) and `OUT\data\game`; open `OUT` in Filediver as the game folder |
| `-tables` | `auto` | with `-loose`: copy the build's type library, entity and armour kit tables into `OUT\data\game`, so old models get their own visibility masks and mounts and the Kit Assembler can assemble them. `auto` = the build of the first file asked for, `none`, or a build. Never in a patch |
| `-header` | `base` | header's unknown fields copied from the named archive in the build, or `zero` |
| `-maxsize` | `0` | skip files larger than this many bytes |
| `-force` | off | replace existing output files |
| `-json` | off | print the result as JSON |
| `-status FILE` | | keep a JSON progress file up to date (stage, done/total, outputs, error, finished) |

Next to the archive it writes `CONTENTS-<archive>.txt`: every file, the build it came from and why it is in.

## Archive layout
Written the way the game lays out its own archives (checked against every archive of an early 2024 build and
of 8.0.0): entries sorted by type hash, then name hash, with types in the same order; main parts after the
table of contents (padded to 256 bytes), each aligned to its type's main alignment (16, or 256 for shader
libraries and flow, copied from the source); `.stream` and `.gpu_resources` parts aligned to at least 64;
per-entry buffer offsets and the header's two size fields are running sums of the main / GPU sizes rounded up
to 256, as in the game's archives. `inspect` checks all of this on any archive, and `verify` compares every
entry byte for byte with the build(s) it came from.

## Lean downloads (`lean`, used by BuildArchiver)
```
patch-exporter lean -source STORE -build 2024-02-08 -cut                    # what the cut content of a build takes
patch-exporter lean -source STORE -build 2024-02-08 -cut -files unit:0x7b4ef100dd15330e
```
`lean` works out which Steam chunks hold some files of one build: its cut content (`-cut`: files the
`-against` build, by default the newest main-branch build, does not have) and/or a `-files`/`-list`
selection, plus everything they reference. On a full game version archive (`-fetch none`, the default)
it reports how much a lean download would take; `-chunks-out FILE` lists the chunks, `-list-out FILE`
writes the picked files for `export -deps none`.

[BuildArchiver](https://github.com/IveConqueredAllTheChippy/Norftech-HD2-Archive)'s **Lean download**
runs it with `-fetch stdio` on a store that has only the build's file list: every time a read needs chunks
the store lacks, `lean` prints `{"need":[sha,...],"why":"..."}` on standard output and waits for
`{"ok":true}` (or `{"ok":false,"error":"..."}`) on standard input; BuildArchiver downloads them from
Steam in the meantime. Reads are batched (all tables of contents first, then each level of references,
then all picked files), so a download needs few round trips. The last line is `{"result":{...}}`.
`-fetch copy:FULLSTORE` copies chunks from a full archive instead, to test a lean run without Steam.

Several builds against the same newest build: the first run writes that build's file list with
`-against-ids-out FILE`, later runs take it with `-against-ids FILE` and don't read its tables of contents
again (BuildArchiver's "All builds"). `-empty-ok` makes a build with nothing to take (no cut content) a success.

### Size table (`sizes`)
```
patch-exporter sizes -source FULLSTORE -cut-list cut-content.tsv -out lean-sizes.tsv.gz [-resume]
```
Measures, on a full game version archive, what lean downloads take: for every build the chunks of its
tables of contents, of its viewing tables and of its cut content (with what it uses); with `-cut-list`
(Filediver's cut-content list) also each listed file in its first and last build, with and without what
it uses; and a last line that counts every chunk once over all builds. BuildArchiver and Filediver ship
this table to show "about X MiB" before a download. It holds sizes, build labels and the list's file
hashes only: no game data, no chunk ids (those stay next to the table in `OUT.chunks/`, for `-resume`).

## Using it from other programs
The command line is the interface: pass a list file (`-list`), read `-json` output or the `-status` file.
Exit code 0 means success. The Go package `patchexport` can also be imported (`Open`, `Resolve`,
`WriteArchive`, `OpenArchiveFiles`).

## Building
```
go test ./...
CGO_ENABLED=0 GOOS=windows go build -ldflags "-s -w -X main.version=v0.1.0" ./cmd/patch-exporter
```
The game format readers come from Filediver; `go.mod` points `github.com/xypwn/filediver` at the HD2 tools
fork's release tag.

## Support Norftech
If you like my work, consider supporting me on [Ko-fi](https://ko-fi.com/fatchippyman).
Every donation goes straight to Norftech R&D (mostly chippy teas). Up the Norf.

## Licence and credits
GPL-3.0-or-later (LICENSE). Written for IveConqueredAllTheChippy's HD2 tools. Built on Filediver
(BSD-3-Clause, see THIRD-PARTY-NOTICES.md); the archive writer started as a test tool in the Filediver fork.
