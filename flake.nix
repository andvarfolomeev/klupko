{
  description = "klupko: a language server that turns any editor into a linked-notes tool";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      version = "0.1.0";
    in
    {
      packages = forAllSystems (pkgs: {
        klupko = pkgs.buildGoModule {
          pname = "klupko";
          inherit version;
          src = self;
          vendorHash = "sha256-hl8OwpvbU8q0PgD7iksp3ktnen9cFkwIo1YzJOJeMtI=";
          subPackages = [ "cmd/klupko" ];
          env.CGO_ENABLED = 0;
          ldflags = [ "-s" "-w" ];

          meta = {
            description = "Language server for markdown notes: [[wikilinks]], backlinks, graph";
            homepage = "https://github.com/andvarfolomeev/klupko";
            mainProgram = "klupko";
          };
        };
        default = self.packages.${pkgs.stdenv.hostPlatform.system}.klupko;
      });

      overlays.default = final: _prev: {
        klupko = self.packages.${final.stdenv.hostPlatform.system}.klupko;
      };

      checks = forAllSystems (pkgs: {
        klupko = self.packages.${pkgs.stdenv.hostPlatform.system}.klupko;
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt-rfc-style);
    };
}
