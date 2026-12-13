{inputs, ...}: {
  # Upstream's nixpkgs, whose toolchains build and test the overlaid tree.
  perSystem = {system, ...}: {
    _module.args.upstreamPkgs = inputs.albedo.inputs.nixpkgs.legacyPackages.${system};
  };
}
