class Volumi < Formula
  desc "Private storage server for your Mac"
  homepage "https://volumi.dev/"
  version "0.1.1"
  license "MIT"

  # Homebrew reads this on a Mac too, so the addresses cannot be inside on_linux.
  if Hardware::CPU.intel?
    url "https://assets.volumi.dev/releases/0.1.1/linux1/volumi-server-0.1.1-linux-amd64.tar.gz"
    sha256 "336f22589eefc76bc9ca71109ddc406db920f6131830b146726811855ef81794"
  else
    url "https://assets.volumi.dev/releases/0.1.1/linux1/volumi-server-0.1.1-linux-arm64.tar.gz"
    sha256 "7674de37f070339f89e8f472cec7b539e86106a197920683057ae47f1c600aeb"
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
