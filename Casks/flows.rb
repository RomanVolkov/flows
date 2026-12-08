cask "flows" do
  version "1.3.6"
  sha256 "0fb54b749c06090703be8d9a40a098c27b5d69106ebf4bb0ca3457b68d696d99"

  url "https://github.com/RomanVolkov/flows/releases/download/v#{version}/Flows-#{version}-darwin-arm64.pkg"
  name "Flows"
  desc "Canvas workspace for AI harnesses, tools, and workflows"
  homepage "https://github.com/RomanVolkov/flows"

  depends_on arch: :arm64
  depends_on macos: :sonoma
  depends_on formula: "go"
  container type: :naked

  installer script: {
    executable: "/usr/sbin/installer",
    args:       ["-pkg", "#{staged_path}/Flows-#{version}-darwin-arm64.pkg", "-target", "CurrentUserHomeDirectory"],
    sudo:       false,
  }
  binary "#{Dir.home}/Applications/Flows.app/Contents/Resources/bin/flows"

  uninstall launchctl: "dev.flows.daemon",
            quit:      "dev.flows.app",
            delete:    [
              "~/.local/bin/flows",
              "~/Applications/Flows.app",
              "~/Library/LaunchAgents/dev.flows.daemon.plist",
            ]
end
