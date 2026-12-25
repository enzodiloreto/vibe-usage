# Packaging templates (Homebrew and Scoop)

This directory holds **templates** for optional package-manager distribution.
They are **not published** and the channels are **not live**.

## What exists

- `homebrew/vibe-usage.rb` — a Homebrew formula template.
- `scoop/vibe-usage.json` — a Scoop manifest template.

Both use the real release archive names produced by `.goreleaser.yaml`:

```
vibe-usage_<version>_darwin_amd64.tar.gz
vibe-usage_<version>_darwin_arm64.tar.gz
vibe-usage_<version>_linux_amd64.tar.gz
vibe-usage_<version>_linux_arm64.tar.gz
vibe-usage_<version>_windows_amd64.zip
vibe-usage_<version>_windows_arm64.zip
```

Placeholders `{{VERSION}}` and `{{SHA256_*}}` must be substituted with the real
values from a release's `checksums.txt` before use.

## What is required to publish (owner-controlled)

- **Homebrew:** an owner-controlled tap repository (for example
  `enzodiloreto/homebrew-tap`) and push credentials. Commit the rendered
  formula as `Formula/vibe-usage.rb`. Users then run
  `brew install enzodiloreto/tap/vibe-usage`.
- **Scoop:** an owner-controlled Scoop bucket repository and credentials. Add
  the rendered manifest to the bucket. Users then run
  `scoop bucket add <bucket>` and `scoop install vibe-usage`.

Until the owner creates those repositories and publishes rendered formulas,
**do not document these channels as available** and do not point users at them.

## Alternative: GoReleaser-native publishing

GoReleaser can publish Homebrew (`brews:`) and Scoop (`scoops:`) directly from
`.goreleaser.yaml`, but doing so requires the same owner-controlled tap/bucket
repositories and a `GITHUB_TOKEN` with write access. That configuration is
intentionally left out until the owner provides the targets.

## License

The repository is currently **unlicensed**. The `license` fields above are
placeholders; set them only after the owner chooses a license.
