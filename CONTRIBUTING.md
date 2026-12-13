# Contributing

Testpilot stays useful by staying small. It is one Go program with no
dependencies outside the standard library, settings in plain files, and a
short script for each kind of machine or git service. Most good changes make
it faster, easier to use, or shorter. Few make it bigger.

## Before you start

Open an issue for anything beyond a small fix, so we can agree on the shape
before you write it. These are usually declined, however well made.

- new dependencies, frameworks or config formats
- a daemon, server, database or web interface
- plugins, abstractions or options that serve one setup
- anything a script could do instead

## Writing code

- Use the standard library and the newest Go.
- Prefer the plain way, and less code over clever code.
- Name things well and comment only what the code cannot say.
- Keep the fast path fast. A runner should boot and start work quickly.
- Print errors a person can act on, and put help in `testpilot help` rather
  than in a separate document.
- Add a test for what you change, and run `go vet ./...` and
  `go test -race ./...` before you push.

Prose in help text and comments is written plainly, in short sentences,
without colons or dashes to join clauses.

## Translating the help

The help in another language is one file named for it, such as
`help/es.txt` for Spanish. Each topic is a section that starts with a line
of `==`, the mark of the English it translates, and the topic's name. The
mark is the first 8 hex digits of the sha256 of `help/TOPIC.txt`, from
`sha256sum help/setup.txt`. When the English changes, its section is shown
in English until it is translated again with the new mark, and
`go test` names it. Leave commands, settings and placeholders such as
NAME=value as they are. Read yours with `LC_ALL=es ./testpilot help setup`.

The languages are English, Português (Brasil), Español (América Latina),
日本語, 한국어, Français and Deutsch, and the words for each are in one
glossary kept with the project. A language is offered only once it has
every topic.

## Commits and pull requests

Keep commits small and their messages short and plain, such as
`fix qemu port clash`. A pull request says what changed, why, and how you
checked it, in a few sentences.

## License agreement

Testpilot is licensed under Apache 2.0. Before a pull request can be merged,
you agree to the [Contributor License Agreement](CLA.md) by ticking the box
in the pull request description. You keep the copyright in your work.
