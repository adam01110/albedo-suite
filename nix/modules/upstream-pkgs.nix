{inputs, ...}: {
  # Albedo's nixpkgs follows the shared suite pin for toolchain builds.
  perSystem = {system, ...}: {
    _module.args.upstreamPkgs = inputs.albedo.inputs.nixpkgs.legacyPackages.${system};
  };
}
