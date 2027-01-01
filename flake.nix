{
  description = "Build OCI images from Nix flakes";

  inputs = {
    devenv = {
      inputs = {
        flake-parts.follows = "flake-parts";
        git-hooks.follows = "git-hooks";
        nixpkgs.follows = "nixpkgs";
      };
      url = "github:cachix/devenv";
    };

    devlib = {
      inputs = {
        devenv.follows = "devenv";
        flake-parts.follows = "flake-parts";
        git-hooks.follows = "git-hooks";
        nixpkgs.follows = "nixpkgs";
        treefmt-nix.follows = "treefmt-nix";
      };
      url = "github:shikanime-labs/devlib";
    };

    flake-parts = {
      inputs.nixpkgs-lib.follows = "nixpkgs";
      url = "github:hercules-ci/flake-parts";
    };

    git-hooks = {
      inputs.nixpkgs.follows = "nixpkgs";
      url = "github:cachix/git-hooks.nix";
    };

    nixpkgs.url = "github:nixos/nixpkgs/nixpkgs-unstable";

    treefmt-nix = {
      inputs.nixpkgs.follows = "nixpkgs";
      url = "github:numtide/treefmt-nix";
    };
  };

  nixConfig = {
    extra-substituters = [
      "https://cachix.cachix.org"
      "https://devenv.cachix.org"
      "https://shikanime-labs.cachix.org"
      "https://shikanime-studio.cachix.org"
      "https://nix-community.cachix.org"
    ];
    extra-trusted-public-keys = [
      "cachix.cachix.org-1:eWNHQldwUO7G2VkjpnjDbWwy4KQ/HNxht7H4SSoMckM="
      "devenv.cachix.org-1:w1cLUi8dv3hnoSPGAuibQv+f9TZLr6cv/Hm9XgU50cw="
      "shikanime-labs.cachix.org-1:ZaVsINKHNJYGzOvNLqwQn3siqkGiFmHyZB5ywqUqpcU="
      "shikanime-studio.cachix.org-1:KxV6aDFU81wzoR9u6pF1uq0dQbUuKbodOSP8/EJHXO0="
      "nix-community.cachix.org-1:mB9FSh9qf2dCimDSUo8Zy7bkq5CX+/rkCWyvRCYg3Fs="
    ];
  };

  outputs =
    inputs@{
      devenv,
      devlib,
      flake-parts,
      git-hooks,
      treefmt-nix,
      ...
    }:
    flake-parts.lib.mkFlake { inherit inputs; } {
      imports = [
        devenv.flakeModule
        devlib.flakeModule
        git-hooks.flakeModule
        treefmt-nix.flakeModule
      ];

      perSystem = { pkgs, lib, ... }: {
        devenv.shells.default.imports = [
          devlib.devenvModules.go
          devlib.devenvModules.nix
          devlib.devenvModules.shell
        ];
        packages.default = pkgs.buildGoModule {
          pname = "wharf";
          version = "v0.1.0";
          src = lib.cleanSource ./.;
          subPackages = [ "cmd/wharf" ];
          vendorHash = null;
          nativeBuildInputs = [ pkgs.makeWrapper ];
          postInstall = ''
            wrapProgram $out/bin/wharf --prefix PATH : ${
              pkgs.lib.makeBinPath (
                with pkgs;
                [
                  nix
                  nix-fast-build
                  nix-eval-jobs
                ]
              )
            }
          '';
          meta = {
            description = "Nix Containers CLI";
            homepage = "https://github.com/shikanime-labs/wharf";
            license = lib.licenses.asl20;
          };
        };
      };

      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
    };
}
