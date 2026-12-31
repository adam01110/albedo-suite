{inputs, ...}: {
  imports = [inputs.treefmt-nix.flakeModule];

  perSystem = {
    # keep-sorted start
    pkgs,
    upstreamPkgs,
    # keep-sorted end
    ...
  }: let
    tomlFormat = pkgs.formats.toml {};

    # Upstream's ruff rules. Relative paths in a --config file resolve from
    # the tree root, so its test/** ignores cover the suite's test/.
    ruffOptions = [
      "--no-cache"
      "--config"
      "${tomlFormat.generate "ruff.toml" {extend = "${inputs.albedo}/pyproject.toml";}}"
    ];
  in {
    treefmt = {
      projectRootFile = "flake.nix";

      # Upstream's Python and Gleam toolchains, as upstream's treefmt uses.
      programs = {
        # keep-sorted start block=yes
        alejandra.enable = true;
        deadnix.enable = true;
        gleam = {
          enable = true;
          package = upstreamPkgs.gleam;
        };
        keep-sorted.enable = true;
        nixf-diagnose.enable = true;
        ruff-check = {
          enable = true;
          package = upstreamPkgs.ruff;
        };
        ruff-format = {
          enable = true;
          package = upstreamPkgs.ruff;
        };
        rumdl-format.enable = true;
        shellcheck = {
          enable = true;
          severity = "style";
        };
        shfmt.enable = true;
        statix.enable = true;
        tombi.enable = true;
        # keep-sorted end
      };

      settings = {
        formatter = {
          # keep-sorted start block=yes newline_separated=yes
          ruff-check.options = ruffOptions;

          ruff-format.options = ruffOptions;
          # keep-sorted end
        };

        global.excludes = [
          # keep-sorted start
          ".tack/*"
          "LICENSES/**"
          "src/**"
          # keep-sorted end
        ];
      };
    };
  };
}
