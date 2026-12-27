class Volumi < Formula
  desc "Private storage server for your Mac"
  homepage "https://volumi.dev/"
  version "0.1.0"
  license "MIT"

  depends_on :linux

  on_linux do
    if Hardware::CPU.intel?
      url "https://assets.volumi.dev/releases/0.1.0/r118/volumi-server-0.1.0-linux-amd64.tar.gz"
      sha256 "acf5c2e3e9caf94491bddd4d4d03053dfc3149b85273153cf6075c12afb6163b"
    else
      url "https://assets.volumi.dev/releases/0.1.0/r118/volumi-server-0.1.0-linux-arm64.tar.gz"
      sha256 "ea06d0ad7182ddec4e9972f6b61aabace257b03da758e38310e62ab2d95f904a"
    end
  end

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
