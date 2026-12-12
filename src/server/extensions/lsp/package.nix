{
  perSystem = {mkGleamPackage, ...}: {
    gleamProjects."extensions/lsp" = mkGleamPackage {
      dir = ./.;
      runtime.files = [../../python/albedo_plugins/lsp.py ../../python/albedo_lsp.py];
    };
  };
}
