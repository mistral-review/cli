# Third-party notices — webui assets

This directory contains the static assets of the embedded local setup
assistant. The project itself is licensed under Apache-2.0; see the
repository `LICENSE`.

All files are copied unmodified from the sibling project
[mistral-review/landing](https://github.com/mistral-review/landing)
(same organization, Apache-2.0), so the installer and the project site
share one visual language. No asset is fetched from a CDN or any third
party at runtime: everything is embedded in the Go binary and served from
the loopback listener only.

## Fonts

### Atkinson Hyperlegible Next

- File: `fonts/atkinson-hyperlegible-next.woff2`
- Copyright 2020-2024 The Atkinson Hyperlegible Next Project Authors
  (<https://github.com/googlefonts/atkinson-hyperlegible-next>)
- License: SIL Open Font License 1.1. Full text:
  [`fonts/OFL-atkinson-hyperlegible-next.txt`](fonts/OFL-atkinson-hyperlegible-next.txt)

### Atkinson Hyperlegible Mono

- File: `fonts/atkinson-hyperlegible-mono.woff2`
- Copyright 2020-2024 The Atkinson Hyperlegible Mono Project Authors
  (<https://github.com/googlefonts/atkinson-hyperlegible-next-mono>)
- License: SIL Open Font License 1.1. Full text:
  [`fonts/OFL-atkinson-hyperlegible-mono.txt`](fonts/OFL-atkinson-hyperlegible-mono.txt)

The fonts are unmodified; the OFL reserved font names apply to any
modified version. The OFL license texts must ship with every distribution
of the binary that embeds these fonts.

## Original assets (project license, no third-party license)

- `fonts/bourrasque.woff2` — the Bourrasque pixel display font, created
  for the Mistral Review project.
- `art/logo.svg`, `art/windsock-mouth.svg`, `art/windsock-mouth-down.svg`,
  `art/windsock-gust.png` — the project's original pixel illustrations
  (the windsock logo and artwork).
- `setup.css` — original stylesheet for the setup wizard; design tokens,
  the pixel-frame technique and the windsock animation derive from the
  landing design system.

These original assets are distributed under the project's Apache-2.0
license, like the rest of the project.
