# Fibe Agent changelog

## Unreleased

### Changed

- Personal and Team Agents can use Chromium by default. It starts only on request. Set `AGENT_BROWSER_POLICY=disabled` to opt out.

### Fixed

- Chromium now starts with the correct image on AMD64 and ARM64 Hosts. An early container exit lets you retry immediately.

## 2027-01-01

### Added

- Trusted personal Agents can open Chromium on demand. Watch the live browser in chat, take control for a sign-in and return the same session to the Agent.
- The Agent README and chat icon now use the Fibe Agents Flourish.

### Fixed

- New Agents show an empty Repository list until you link a Playground. Invalid or unreadable links still report errors.
