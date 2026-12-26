{
  pkgs,
  lib,
  config,
  inputs,
  ...
}:

{
  # Reproducible toolchain for update-assistant (Go CLI + local llama.cpp engine).
  languages.go.enable = true;

  packages = with pkgs; [
    git
    curl
    jq
    gopls
    gotools
  ];

  env = {
    # Pure-Go build (modernc.org/sqlite) -> static binary, no cgo toolchain needed.
    CGO_ENABLED = "0";
    # devenv points GOPATH at .devenv/state/go; keep the build cache inside the project too.
    GOCACHE = "${config.devenv.root}/.cache/go-build";
    # Make HTTPS calls (Go module proxy, GitHub, Hugging Face) work from the Nix shell.
    SSL_CERT_FILE = "${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt";
  };

  scripts = {
    build.exec = "go build -o bin/update-assistant ./cmd/update-assistant";
    # note: not named `test` — that collides with the bash builtin
    gotest.exec = "go test ./...";
    vet.exec = "go vet ./...";
    run.exec = "go run ./cmd/update-assistant \"$@\"";
  };

  enterShell = ''
    echo "update-assistant devenv | $(go version) | $(git --version)"
    echo "commands: build, gotest, vet, run | LLM engine: ./bin/update-assistant llm setup"
  '';

  enterTest = ''
    go version
    git --version
  '';
}
