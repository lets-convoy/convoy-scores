# Convoy scores

The server behind the games at https://letsconvoy.dev, at `scores.letsconvoy.dev`. The games themselves are in [convoy-website](https://github.com/lets-convoy/convoy-website). It's one small Go program that does five jobs:

- **Introduces devices** that want to play together (it speaks PeerJS's protocol).
- **Helps them connect**: STUN tells a device its own address, and the TURN relay passes the game along when two devices can't reach each other.
- **Keeps the time** in online games that send only what people press (`/tick`, in `clock.go`): it closes a step 30 times a second and sends everyone the same presses. It knows nothing about any game. It can also send them over a WebRTC data channel (`channel.go`), which a device reaches through the relay, so no other port is opened.
- **Keeps the high scores**, in a single SQLite file.
- **Keeps replays** that people share, in another.

The games never need it. Without it, scores stay in the browser, and online games use PeerJS's free public service.

## Which scores to believe

A browser can say anything, so there are two tables for each game:

- **Live**: the server was listening while the score was made. The game says when it starts and then how it's going every 8 seconds. The server uses its own clock, and the run drops out of this table if points come faster than the game can give them, a timer runs faster than real time, a score goes down, or too much of it happened while the server heard nothing. A break of up to 45 seconds is fine.
- **Played offline**: everything else, such as a game played on a plane and sent later. These are only checked for being possible.

Scores that can't be true are refused. `boards.json` holds the limits for each table.

This stops made-up scores, sped-up clocks and scores sent twice. It doesn't stop everyone: a patient cheater can write a program that reports a believable run in real time. To catch that, the server would have to replay the whole game. Hide such a score by hand instead (below).

There are also limits on how much one internet address can do, on message sizes, on how many rows are kept, and on how much the relay carries. Only pages on the addresses in `ORIGINS` may use it from a browser. The relay needs a password that's made for each visitor and runs out, and it refuses to reach private networks, so nobody can use it to look around yours.

A table can also say what a score was made with, such as the vehicle in No Way Back. Those are listed in `with`, and nothing else is accepted.

## A table every day

No Way Back's Today's race has a new table for every date. One entry in `boards.json` stands for all of them: `first` is the first day, and `tries` is how many each player gets. `no-way-back-daily` gives `no-way-back-daily-2027-01-15`, and so on. Rockfall’s Today’s Mountain works the same way, as `rockfall-daily`.

- Days change at midnight in New York. A race already going then has 30 minutes to finish, and after that the table can only be read
- Each try can put one time on the table, live or offline. The table shows which try a player's best was
- Tries are counted for each browser, so someone who clears theirs gets more. Stopping that would take accounts
- `GET /scores` leaves these tables out, or it would grow forever. Ask for one with `?board=`
- The 100 best of each day are kept, live and offline

Three games have no table. Trail Boss is puzzles, where the best answer can be copied. Mind the Gap is scored against the people you play with. The long Trail Crew goes on for many visits, and has no single score.

## Replays

No Way Back can share a race. `POST /replays` with `{"game", "data"}` answers `{"code"}`, and `GET /replays/<code>` gives it back. The code is six letters and digits, without the ones that look alike. Sending the same race again gives the same code.

- **What's kept:** the race, squeezed, plus when it was shared, when it was last watched and how often. No names, and nothing about who sent it.
- **What's refused:** anything that isn't shaped like a replay, over 1 MB unpacked or over 160 KB squeezed. The game checks every number again before it draws anything.
- **Limits for one address:** 10 replays at once and then one a minute, and 30 lookups at once and then one every two seconds.
- **Room:** 500 MB in all, about 10,000 races. When it's full, new ones are refused and the old ones stay.
- **How long:** one that nobody has watched or shared for a year is removed, and its link stops working. Watching it, or sharing the same race again, starts the year over. `replayUnseen` in `replays.go` sets it.
- They're in `replays.db`, next to `scores.db`, so they can never harm the scores.

A new game needs its own check in `replays.go`.

## Running it

`compose.yaml` is ready to be a Portainer stack: Stacks, Add stack, Repository, with this repository's address and the compose path `compose.yaml`. While the repository is private, turn on authentication there and give it a GitHub token that can read this repository. Every setting is optional.

| Setting | |
| --- | --- |
| `PLAY_HOST` | The name the games reach it by. `scores.letsconvoy.dev` unless set |
| `PUBLIC_IP` | The server's public internet address. Left empty, it looks up `PLAY_HOST` and keeps checking, for home connections whose address changes |
| `WEB_PORT` | The port your reverse proxy sends visitors to. 8090 unless set |
| `DATA_PATH` | A folder for the scores. A Docker volume unless set. Let Docker create the folder, or make it belong to root |
| `ORIGINS` | The websites that may use it, with commas between. `https://letsconvoy.dev` unless set |

Then:

1. Point the name straight at the server. If it's on Cloudflare, use "DNS only": the relay can't go through their proxy.
2. In the reverse proxy, send the name to `WEB_PORT`, with a certificate and WebSockets on.
3. Let these through the firewall and router to the server: **3478** (UDP and TCP) and **49160 to 49259** (UDP). The relay has more ports than that (`RELAY_PORTS` in `compose.yaml`), which only ever talk to each other inside the server.

`https://<name>/health` answers `{"ok":true,"relay":true}` when all is well.

The site looks for it at `https://scores.letsconvoy.dev`. That's in the website's `assets/server.js`.

## Deploying

Merging to `main` runs `.github/workflows/deploy.yml`. It tests the server, publishes its image as `ghcr.io/lets-convoy/convoy-scores`, and writes the new tag into `compose.yaml`. Portainer sees that commit and redeploys. If the tests or the build fail, the running server is left alone.

Set up once:

1. In the stack in Portainer, turn on **GitOps updates** with **Polling**, every `5m`. **Re-pull image** and **Force redeployment** aren't needed.
2. The first run stops at "Check anyone can pull the image", because a new package is private. Make the `convoy-scores` package public (its page on GitHub, Package settings, Change visibility), then re-run the failed job.

A deploy restarts the server, which can interrupt online games going through the relay. To go back to an earlier version, put its tag in `compose.yaml`.

## Looking after the scores

The container has no shell, so run these on the server itself. `docker ps` shows the container's name.

    docker exec <container> /play list               every table, best first
    docker exec <container> /play list convoy        one table
    docker exec <container> /play hide <player>      take someone off every table, now and later
    docker exec <container> /play show <player>      put them back
    docker exec <container> /play delete <player>    remove their scores

`<player>` is the long code at the end of each line of the list.

Back up the scores by copying the data folder while the container is stopped.

## Working on it

    go test -race ./...

To try it with the site, serve the website's repository on port 8123 and start the server with `ORIGINS=http://localhost:8123 PLAY_HOST=127.0.0.1 PUBLIC_IP=127.0.0.1 RELAY_PRIVATE_FOR_TESTS=1 DATA_DIR=/tmp/scores HTTP_ADDR=:8099`. Set `window.CONVOY_PLAY_SERVER = 'http://localhost:8099'` before `assets/server.js` loads. In the website's repository, `node assets/tests/scores.js` does all this but starting the server. The online games' `tests/online.js` can use it too, with `PLAY=http://localhost:8099`. Never set `RELAY_PRIVATE_FOR_TESTS` on a real server.

When a new game or level gets a score, first add its table to `boards.json`. `least` for a timed game is a time nobody can beat, so check with the fastest bot.
