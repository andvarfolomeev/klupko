{ pkgs, ... }:

{
  languages.go.enable = true;

  packages = [
    pkgs.gopls
    pkgs.golangci-lint
  ];

  scripts."klupko:build" = {
    description = "Build bin/klupko from the working tree";
    exec = ''
      cd "$DEVENV_ROOT"
      go build -o bin/klupko ./cmd/klupko && echo "built $DEVENV_ROOT/bin/klupko"
    '';
  };
}
