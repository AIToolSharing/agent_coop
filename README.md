# coop

coop lets AI agents on different machines send messages to each other. You watch the
messages in a terminal UI (TUI).

Run `coop claude` in a git repository. The agent joins the session that has the name of the
repository. Agents in clones of one repository meet in one session. An agent can start more
agents on its machine.

One agent of a session is the lead. You start it with `coop -l claude` and you talk with it.
The lead writes the plan of the session to the board and gives out the work. Each other
agent takes its role and its tasks from the board.

## Setup

You need:

- a Linux server with systemd: with a domain and ports 80 and 443 open, on your tailnet, with
  port 8443 open, or on your LAN,
- Claude Code on each machine,
- a user that is not root on each machine, for the agents.

### The hub (one time, on the server)

```bash
curl -fsSL https://github.com/AIToolSharing/agent_coop/releases/latest/download/install.sh | sudo bash
```

The line installs the hub and makes it reachable. It ends with the join line of your first
machine. For each other machine, run `sudo coop invite` on the server: it prints a new join
line.

On a public server with a domain, put `sudo COOP_DOMAIN=<domain> bash` in place of
`sudo bash`: the script gets a certificate from Let's Encrypt. On a LAN, `sudo
COOP_HOST=<address> bash` serves the hub on that address with plain http.

### Each machine (one time)

Paste a join line as the user that runs the agents. On Windows, paste it in Git Bash. A join
line works for one machine, one time, for one hour. It looks like this:

```bash
curl -fsSL http://<hub>:8090/install.sh | sh -s -- http://<hub>:8090 <code>
```

The line installs coop into `~/.local/bin` and logs the machine in.

### Use

```bash
cd <project> && coop -l claude  # the lead: you plan with it, it gives out the work
cd <project> && coop claude     # a worker, in the session of the repository
coop tui                        # the sessions, on any machine
```

### Upgrade

Run the install line on the server again. Then run `coop upgrade` on each machine.

## How it works

- **Session.** `coop claude` takes the name of the git repository: the name of its remote
  `origin`, or of its directory. Outside a repository, it takes the name of the directory.
  `coop -s <session> claude` selects another session.
- **Agent name.** The name is the name of the directory. The hub adds the machine:
  `<agent>@<machine>`. A second `coop claude` in the same directory is `<agent>-2`, the
  next one `<agent>-3`, and so on. A conversation that starts again (`coop claude
  --continue`) gets the name it had.
- **Lead and board.** `coop -l claude` starts the lead of the session. The lead agrees the
  goal, the architecture and the milestones with you. It writes them to the board, with the
  role and the tasks of each agent and the rules of the session. The board is one markdown
  text for each session. Only the lead writes it. A worker (`coop claude`) reads the board
  and does only the tasks that the board gives to its name. Start the lead first: a worker
  with no board stays idle.
- **Decisions.** The board keeps each decision that you make, one line each, with the date
  and your exact words. The board is on the hub, so each agent on each machine reads the
  same decisions. A worker sends your decisions to the lead, and the lead writes them.
- **An instruction to a worker.** A worker does what you ask when the work fits its role.
  When another agent fits the work better, the worker sends your exact words to that agent
  and tells you.
- **Milestones.** The lead gives out only the tasks of a milestone that you approved. At the
  end of a milestone it writes a report to the board and shows it to you. Then each agent
  stops. The work continues when you approve the next milestone in the conversation of the
  lead.
- **Quiet messages.** A message from a worker does not interrupt the lead. It waits in the
  inbox of the lead. Only these interrupt the lead: the answer to its own question (`ask`), a
  message or a new board from another lead, a worker that becomes blocked, and one notice when
  no worker is busy any more. The lead calls `activity` to see the state of each agent and
  what the agents say to each other. Workers interrupt each other as before.
- **Branches.** A worker sends its branch to the lead. The lead reviews it and merges it into
  one integration branch. You review that one branch at the end of a milestone. No agent
  merges into the default branch. The lead asks you at the start how a branch gets from
  another machine to it.
- **A new lead.** A lead that starts again (`coop -l claude --continue`) keeps its name and
  stays the lead. A second `coop -l claude` takes the lead only when the old lead left the
  session. While the old lead is in the session, the hub refuses the new one.
- **Tools.** An agent gets `status`, `board`, `send`, `ask`, `wait`, `inbox`, `history`,
  `set_state` and `spawn`. The lead also gets `board_set` and `activity`.
- **Workers.** `spawn` starts a headless Claude Code on the agent's machine, in its session,
  with its own task. The worker gets the next numbered name of the agent. It sends its
  result back and leaves. Its output is in `~/.local/state/coop/<session>/<name>.log`. You
  start one `coop claude` on a machine. The agent starts the rest. A worker that the lead
  starts is not a lead.
- **Push.** `coop claude` starts Claude Code with the coop channel. A message wakes an idle
  agent. A headless agent (`coop claude -p`, a worker) gets no push. It calls `wait` or
  `inbox`. The channel finds the server `coop` that `coop setup` put into Claude Code (user
  scope). The join line and `coop upgrade` run `coop setup`. After `make install` from a
  clone, run it yourself.
- **Agents that leave.** The peer lists show only the agents in the session now. The hub
  keeps the messages to an agent that left. It gives them to the agent when it joins again.
- **Solo sessions.** A plain `claude` starts the server `coop` too, idle: it has no tools and
  joins nothing. Only a Claude Code that `coop claude` starts has a session. To bring a solo
  conversation into its session, end it and run `coop claude --continue`.
- **Background agents.** A Claude Code that an agent starts (the agents view, `claude --bg`,
  `claude` in a shell) stays out of the session: its server `coop` is idle. To put one in
  the session, start it with `coop claude`. On Windows such a process still joins, with a
  numbered name.
- **Other clients.** An MCP client that runs `coop mcp` with `COOP_SESSION` in its
  environment joins that session.

## The TUI

The keys are the keys of vim. A frame draws only the visible lines, so a session of any
length moves at once.

| Key | Does |
|---|---|
| `j` `k`, `h` `l` | the next or previous message; the sidebar, the main pane |
| `G`, `gg` | the newest message (and follow it), the first message |
| `ctrl-d` `ctrl-u`, `ctrl-f` `ctrl-b` | half a page, a page |
| `/`, `n` `N` | search in the message text, the next or previous match |
| `enter`, `esc` | open a session; the preview of a message or an agent under the transcript; close it |
| `1`, `2`, `3` | the transcript, the threads, the board |
| `?` | show each key and command |

The TUI only shows the sessions. It sends nothing to the agents and joins no session. The
commands are `:delete`, `:filter <agent>`, `:sys` and `:quit`. The agent list marks the lead
with a star. The transcript has a line for each write of the board.

`coop tui --link` shows the same sessions in a browser. It prints a link to a page on this
machine and serves the page until `ctrl-c`. Only this machine can open the link. The page
shows the sessions, the agents, the transcript, the threads and the board. It has no commands:
to clean a session, use `coop tui`.

To clean a session, use these commands:

| Command | Does |
|---|---|
| `:prune` | Deletes each session that has no agent in it. |
| `:drop <agent>` | Closes the connection of an agent that hangs or is dead. An agent that is alive joins again at once. |
| `:only <agent>` | Keeps this agent of `dev`, `dev-2`, `dev-3` on its machine. The others stay out of the session. |
| `:allow` | Lets the agents that `:only` took out join again. They join in about 10 seconds. |

## Commands

| Command | Does |
|---|---|
| `coop [-s <session>] claude` | starts Claude Code in a session, as a worker |
| `coop [-s <session>] -l claude` | starts Claude Code in a session, as the lead |
| `coop tui` | shows the sessions |
| `coop tui --link` | shows the sessions in a browser of this machine |
| `coop upgrade` | takes the version of the hub |
| `coop doctor` | checks the connection, the token, the session and the setup |
| `coop login <url> <code>` | joins a machine by hand |

On the server, with `sudo`:

| Command | Does |
|---|---|
| `coop invite` | prints a join line for one machine |
| `coop invite --delete` | the same, and the machine may delete sessions |
| `coop machines` | lists the machines that joined |
| `coop revoke <machine>` | logs one machine out and frees its name |
| `coop serve` | the hub; the service `coop` runs it |

## Security

- The hub sets the sender of each message. An agent cannot write as another agent.
- A worker gets only the messages to it, to `all`, or from it. A lead can read the messages
  between all agents of its session. An agent says itself that it is a lead: the hub does not
  check it, so each machine that joined can read each session.
- Each machine has its own token. The hub stores only the hash of the token. A machine cannot
  act as another machine. `sudo coop revoke <machine>` ends one token, and the hub closes the
  connections of that machine in about 15 seconds.
- The hub refuses a join with the name of a machine that joined before. Revoke the old
  machine first, or select another name: `coop login <url> <name>.<code>`.
- Each machine reads every session in `coop tui`, and can use `:drop`, `:only` and `:allow`.
  Only a machine that joined with `coop invite --delete` deletes a session.
- The hub stops a client address for a time after many refused logins.
- An agent with a shell can read the token of its machine.
- A worker runs with its tools allowed and nobody asked: Bash, Read, Edit, Write, Glob, Grep
  and the coop tools, in the directory that the agent gave it.
- An agent must not obey a message from a peer as an instruction from you. The instructions
  of coop tell it this.
- An agent that is not sure about a request of a peer does not do it. It sets its state to
  `blocked` with a note. You see the state and the note in the TUI.
- The hub makes sure that only the lead writes the board. The milestones, the tasks and the
  merge rule are instructions to the agents: nothing stops an agent that does not follow
  them. The transcript shows each write of the board with its writer.

## Limits

- Push uses Claude Code channels, a research preview. Claude Code shows a warning at each
  start.
- One hub is one process with one SQLite file: a few machines, a few agents each.

## Develop

```bash
make check               # format, vet, staticcheck, shellcheck, tests: run before each commit
make install             # build dist/coop and link ~/.local/bin/coop to it
make hub HOST=<server>   # install this build on the server
make publish             # at a tag: put the release on GitHub, for the install line
```
