# Homebrew cask for OpenMessage. This repo is its own tap:
#
#     brew update
#     brew tap maxghenis/openmessage https://github.com/MaxGhenis/openmessage
#     brew install --cask maxghenis/openmessage/openmessage
#
# It needs Homebrew 5.1.11 (May 2026) or newer. Older versions read
# `macos: :sonoma` as macOS 14 only, and refuse to install on later ones.
#
# To update it for a release, see docs/release-checklist.md.

cask "openmessage" do
  version "0.2.9"
  sha256 "a0f96618f65b4ecbc7bbe005229040fd70ccaa9e760b0b48761d36a6f7bd9ad9"

  url "https://github.com/MaxGhenis/openmessage/releases/download/v#{version}/OpenMessage.dmg"
  name "OpenMessage"
  desc "Local-first desktop for SMS, RCS, WhatsApp, and Signal with built-in MCP"
  homepage "https://openmessage.ai/"

  depends_on macos: :sonoma

  app "OpenMessage.app"

  zap trash: [
    "~/Library/Application Support/OpenMessage",
    "~/Library/Caches/com.openmessage.app",
    "~/Library/HTTPStorages/com.openmessage.app",
    "~/Library/Preferences/com.openmessage.app.plist",
    "~/Library/WebKit/com.openmessage.app",
  ]
end
