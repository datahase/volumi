class Volumi < Formula
  desc "Private storage server for your Mac"
  homepage "https://volumi.dev/"
  version "0.1.0"
  license "MIT"
  revision 1

  # Homebrew reads this on a Mac too, so the addresses cannot be inside on_linux.
  if Hardware::CPU.intel?
    url "https://assets.volumi.dev/releases/0.1.0/r119/volumi-server-0.1.0-linux-amd64.tar.gz"
    sha256 "d933ed5e9d9a0d2f89b8d059dbe1cdd2a56632e54c4fcdfce27073af3eceadac"
  else
    url "https://assets.volumi.dev/releases/0.1.0/r119/volumi-server-0.1.0-linux-arm64.tar.gz"
    sha256 "171483c1603673efd783837c6409ec81f6ee22d5f39ade2ae52bc78a7d4a029c"
  end

  depends_on :linux

  def install
    odie "Volumi Server requires a 64-bit Linux CPU" unless Hardware::CPU.is_64_bit?

    bin.install "volumi-server" => "volumi"
    # The older name, for scripts and installed services.
    bin.install_symlink "volumi" => "volumi-server"
    prefix.install "THIRD_PARTY_NOTICES.txt"
  end

  def caveats
    <<~EOS
      Keep another copy of every file you put on it.
      Open the drive with the Volumi app for Mac: https://volumi.dev/

      Connect this computer to Tailscale, then create a drive with:
        volumi setup
      Homebrew never starts a server or changes a drive. After an upgrade, stop
      and start your server yourself to use the new version.
    EOS
  end

  test do
    assert_equal version.to_s, JSON.parse(shell_output("#{bin}/volumi version")).fetch("version")
    system bin/"volumi", "init", "--data-dir", testpath/"drive"
    report = shell_output("#{bin}/volumi-server doctor --data-dir #{testpath}/drive")
    assert_equal "store reopened", JSON.parse(report).fetch("check")
  end
end
