# Licensing Policy

This document summarizes how xocode is licensed, what obligations apply to
users and operators, how contributions are accepted, and how future relicensing
or commercial licensing works. It is provided for clarity and does not
constitute legal advice. In the event of any conflict between this summary and
[LICENSE](LICENSE) or [CLA.md](CLA.md), those agreements govern.

## Default open-source license and scope

xocode is licensed under the GNU Affero General Public License v3.0 only
(`AGPL-3.0-only`). The complete verbatim text lives in [LICENSE](LICENSE).

Unless a file or subdirectory explicitly carries a different license notice,
`AGPL-3.0-only` applies to the entire repository. That scope includes the CLI,
the TUI, the embedded Orchestrator V2 runtime, provider adapters, checkpoint
and workflow engines, and documentation.

## AGPL-3.0-only obligations

Using xocode under `AGPL-3.0-only` carries copyleft obligations when you
distribute copies or operate a modified version as a network service.

When you distribute unmodified or modified copies of xocode (including binaries
or source archives), you must preserve existing copyright and license notices,
keep `LICENSE` and `NOTICE` intact, and provide recipients with the
Corresponding Source under `AGPL-3.0-only`.

Under Section 13 of `AGPL-3.0-only`, if you modify xocode and allow users to
interact with the modified version remotely through a computer network, your
modified version must prominently offer all users interacting with it remotely
an opportunity to receive the Corresponding Source of your modified version at
no charge under `AGPL-3.0-only`.

## Relicensing and commercial licensing

xocode Maintainers (`tyk-swe`) reserve the right to change the license of
future releases of xocode and to offer commercial or alternative license
agreements alongside `AGPL-3.0-only`.

Existing releases already published under `AGPL-3.0-only` remain available under
`AGPL-3.0-only` according to the terms of that license. Future versions,
enterprise distributions, or private licensing arrangements may be offered
under different open-source, source-available, or commercial terms.

Organizations that want to modify and deploy xocode without the copyleft and
network source disclosure requirements of `AGPL-3.0-only`, or that need
commercial licensing terms, can contact `support@mail.tyk.sh`.

## Contributions

All contributions to xocode are governed by the
[Contributor License Agreement](CLA.md). Contributors keep copyright ownership
of their work and grant xocode Maintainers (`tyk-swe`) a perpetual, irrevocable
copyright and patent license that includes the right to sublicense and
relicense contributions under alternative or commercial licenses.

Contributors should read [CLA.md](CLA.md) and
[CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request and confirm
acceptance in the pull request template.

## Third-party dependencies and upstream attribution

To keep xocode eligible for future relicensing and commercial licensing,
third-party Go dependencies compiled into the binary must use permissive or
weak file-level copyleft licenses (`Apache-2.0`, `BSD-2-Clause`,
`BSD-3-Clause`, `ISC`, `MIT`, `MPL-2.0`, `Unicode-DFS-2016`, `Unicode-3.0`).
Third-party strong-copyleft dependencies (such as AGPL, GPL, or LGPL) are
disallowed.

xocode is a Go CLI and TUI port and adaptation of the Orchestrator V2
architecture, domain contracts, event/outbox/projection model, provider adapter
interfaces, hidden-ref Git checkpointing, and workflow semantics from T3 Code
(`Copyright (c) 2026 T3 Tools Inc.`, licensed under the MIT License). The full
attribution and required MIT notice are preserved in [NOTICE](NOTICE).

## Trademarks and branding

Consistent with Section 7(e) of `AGPL-3.0-only`, the copyright license in
[LICENSE](LICENSE) does not grant any trademark, service mark, trade name, or
branding rights in "xocode" or associated logos and marks. Forks, modified
builds, and third-party hosted services must not use those names or marks in a
way that suggests official affiliation or endorsement by xocode Maintainers
(`tyk-swe`).
