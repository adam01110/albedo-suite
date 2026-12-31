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

      programs = {
        # Nix.
        # keep-sorted start
        alejandra.enable = true;
        deadnix.enable = true;
        nixf-diagnose.enable = true;
        statix.enable = true;
        # keep-sorted end

        # Gleam, with upstream's toolchain as its treefmt uses.
        gleam = {
          enable = true;
          package = upstreamPkgs.gleam;
        };

        # Markdown.
        rumdl-format.enable = true;

        # Python, with upstream's toolchain as its treefmt uses.
        # keep-sorted start block=yes
        ruff-check = {
          enable = true;
          package = upstreamPkgs.ruff;
        };
        ruff-format = {
          enable = true;
          package = upstreamPkgs.ruff;
        };
        # keep-sorted end

        # Shell.
        # keep-sorted start block=yes
        shellcheck = {
          enable = true;
          severity = "style";
        };
        shfmt.enable = true;
        # keep-sorted end

        # TOML.
        tombi.enable = true;

        # Any language.
        keep-sorted.enable = true;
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
