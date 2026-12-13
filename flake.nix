{
  description = "Albedo extensions, source integrations, and Home Manager configuration";

  outputs = {self, ...} @ args: let
    overrides = args.tackOverrides or {};
    inputs =
      (import ./.tack {inherit overrides;})
      // {
        self = self // {inherit inputs;};
      };
    inherit (inputs) flake-parts import-tree;
  in
    flake-parts.lib.mkFlake {inherit inputs;} {
      systems = [
        # keep-sorted start
        "aarch64-linux"
        "x86_64-linux"
        # keep-sorted end
      ];
      imports = [(import-tree ./nix/modules)];
    };
}
