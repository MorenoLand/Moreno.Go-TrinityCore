# Completion plan

This plan covers what is left to finish the server engine, the order it gets done in, and what counts as finished. Sizes are lines of `.cpp` and `.h` in the C++ reference under `src/server`, counted 2026-12-23.

## Where it stands

| | Lines | Share |
| --- | ---: | ---: |
| Game engine (`game/`) | 369,937 | 100% |
| Compared with the reference and matched | 200,046 | 54% |
| Still to compare | 169,891 | 46% |

- The count goes by whole folders. A folder counts as compared when its audit is closed; small known gaps stay on the open list below.
- "Still to compare" does not mean missing. Most of those areas already have working Go code that has not been checked against the reference.
- `scripts/` (316,763 lines) is not in these numbers. It is phase 2.

## What finished means

A work package is finished only when all of these hold:

1. Every function in its reference files was compared by name with the Go code: same conditions, order, packets, database writes and timers.
2. Missing behaviour is written and simulated or placeholder code is replaced, with the old path deleted.
3. Its behaviour is tested against real game data, including the lock and deadlock checks.
4. `go build ./...`, `go vet`, `gofmt` and `git diff --check` pass, plus the Lua checker when scripts changed.
5. It is pushed, and its row below is updated in the same commit.

Anything left out goes on the open list with a reason. A package with an open item that players can notice is not finished.

## Phase 1: engine

Hours are continuous running time at the recent audit pace of about 3,700 lines an hour. Packages that need a rewrite take longer.

| # | Package | Reference folders | Lines | Hours | Status |
| ---: | --- | --- | ---: | ---: | --- |
| 1 | Arenas and arena teams | `Battlegrounds` (arena files) | 2,995 | 1 | Code written, tests not run, not pushed |
| 2 | Social and economy | `Cache`, `Calendar`, `Mails`, `Guilds`, `Groups`, `Loot`, `Chat` | 18,551 | 5 | Cache and calendar drafted |
| 3 | Dungeons and combat | `Instances`, `DungeonFinding`, `Combat`, `Conditions`, `Grids`, `DataStores` | 18,159 | 5 | Not started |
| 4 | Packet handlers | `Handlers` | 20,329 | 5.5 | Battleground handler done |
| 5 | World data loading | `Globals` | 12,590 | 3.5 | Not started |
| 6 | Creature AI | `AI` without `NpcBots` | 16,623 | 4.5 | Not started |
| 7 | Spell script base | `Spells/SpellScript` | 2,245 | 0.5 | Not started |
| 8 | Lua engine | `LuaEngine` | 26,332 | 7 | Not started |
| 9 | NPC bots | `AI/NpcBots` | 52,067 | 14 | Not started |
| | **Total** | | **169,891** | **46** | |

Packages 1 to 7 are what normal players touch: 91,492 lines, about 25 hours. NPC bots and the Lua engine come last because they are the largest and nothing else in phase 1 waits for them.

## Running packages in parallel

Packages 2, 3, 6, 8 and 9 mostly touch different files and can run at the same time, each on its own branch. Packages 4 and 5 touch shared files and run alone. One owner reviews, tests and merges every branch; builds and test runs stay one at a time.

## Milestones

| Milestone | Packages | Result |
| --- | --- | --- |
| M1 | 1, 2 | Arenas, guilds, groups, loot, mail, chat and calendar match the reference |
| M2 | 3, 4, 5 | Dungeons, dungeon finder and every client packet match |
| M3 | 6, 7 | Creature and scripted AI match |
| M4 | 8, 9 | Lua engine and NPC bots match; the engine is complete |
| M5 | Phase 2 | Boss, zone, spell and command scripts match |

## Phase 2: scripts

Not measured against the Go and Lua code yet. The first task is an inventory of which scripts exist, which are missing and which are unchecked; no hours are promised before that.

| Area | Lines |
| --- | ---: |
| Northrend | 116,562 |
| Eastern Kingdoms | 52,608 |
| Outland | 37,207 |
| Spells | 35,064 |
| Kalimdor | 32,751 |
| Commands | 23,032 |
| World, outdoor PvP, battlefield, events, custom, pets | 19,539 |

## Open list

Known gaps in areas already compared:

- Creature spawn model selection.
- Pet spell costs based on created health and mana.
- Health and mana gains in the level-up packet.
- Dependent spell learning details.
- Cleaning up abandoned quests with the character cleaner flag.
- GM trade log entries for mail.
- The waypoint script loader.
- Two script conditions: the Thorim arena leap and the Nagrand banner.
- About 370 unused functions and constants left from older code.

## Rules that keep it moving

- One package at a time per owner, finished before the next one starts.
- Progress is reported only from the tables above, never from commit counts.
- No new features and no unrelated cleanup until M4.
- Work that stays unpushed for more than one day is split into smaller pushes.
