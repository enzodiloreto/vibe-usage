# Homebrew formula template for vibe-usage.
#
# STATUS: TEMPLATE ONLY — NOT PUBLISHED. Publishing requires an owner-controlled
# tap repository (e.g. github.com/enzodiloreto/homebrew-tap) and credentials.
# Do not treat the Homebrew channel as live until the owner pushes this formula
# to a tap and users can `brew install` it.
#
# To release: substitute {{VERSION}} and each {{SHA256_*}} with the real values
# from the release's checksums.txt, update the `url` version segment, then commit
# this file to the tap as Formula/vibe-usage.rb.
#
# Archive naming (from .goreleaser.yaml / dist/):
#   vibe-usage_<version>_darwin_amd64.tar.gz
#   vibe-usage_<version>_darwin_arm64.tar.gz
#   vibe-usage_<version>_linux_amd64.tar.gz
#   vibe-usage_<version>_linux_arm64.tar.gz

class VibeUsage < Formula
  desc "Local token-usage and cost dashboard for Mistral Vibe (zero JavaScript)"
  homepage "https://github.com/enzodiloreto/vibe-usage"
  version "{{VERSION}}"
  license :unknown # TODO owner: set once a license is chosen; repo is currently unlicensed

  on_macos do
    on_arm do
      url "https://github.com/enzodiloreto/vibe-usage/releases/download/v{{VERSION}}/vibe-usage_{{VERSION}}_darwin_arm64.tar.gz"
      sha256 "{{SHA256_DARWIN_ARM64}}"
    end
    on_intel do
      url "https://github.com/enzodiloreto/vibe-usage/releases/download/v{{VERSION}}/vibe-usage_{{VERSION}}_darwin_amd64.tar.gz"
      sha256 "{{SHA256_DARWIN_AMD64}}"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/enzodiloreto/vibe-usage/releases/download/v{{VERSION}}/vibe-usage_{{VERSION}}_linux_arm64.tar.gz"
      sha256 "{{SHA256_LINUX_ARM64}}"
    end
    on_intel do
      url "https://github.com/enzodiloreto/vibe-usage/releases/download/v{{VERSION}}/vibe-usage_{{VERSION}}_linux_amd64.tar.gz"
      sha256 "{{SHA256_LINUX_AMD64}}"
    end
  end

  def install
    bin.install "vibe-usage"
  end

  test do
    assert_match "vibe-usage", shell_output("#{bin}/vibe-usage --version")
  end
end
