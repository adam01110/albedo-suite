{
  perSystem = {mkGleamPackage, ...}: {
    gleamProjects."extensions/linter" = mkGleamPackage {
      dir = ./.;
      runtime.files = [../../python/albedo_plugins/linter.py ../../python/albedo_linter.py];
    };
  };
}
