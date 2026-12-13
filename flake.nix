{
  description = "soulshack: an IRC chatbot";

  inputs = {
    # the 26.11 pre-release; nixos-26.11 once that branch exists
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    gomod2nix = {
      url = "github:nix-community/gomod2nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      gomod2nix,
    }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        # development on a Mac
        "aarch64-darwin"
      ];
    in
    {
      packages = nixpkgs.lib.genAttrs systems (
        system:
        let
          soulshack = nixpkgs.legacyPackages.${system}.callPackage ./nix/package.nix {
            inherit (gomod2nix.legacyPackages.${system}) buildGoApplication;
          };
        in
        {
          inherit soulshack;
          default = soulshack;
        }
      );

      # `nix flake check` builds every package; CI runs just that.
      checks = self.packages;

      # `nix develop`: the go toolchain, gomod2nix, and what the shell tools call.
      devShells = nixpkgs.lib.genAttrs systems (system: {
        default = nixpkgs.legacyPackages.${system}.mkShell {
          packages = [
            nixpkgs.legacyPackages.${system}.go
            gomod2nix.packages.${system}.default
            nixpkgs.legacyPackages.${system}.jq
            nixpkgs.legacyPackages.${system}.curl
          ];
        };
      });
    };
}
