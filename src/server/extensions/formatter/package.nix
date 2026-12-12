{
  perSystem = {mkGleamPackage, ...}: {
    gleamProjects."extensions/formatter" = mkGleamPackage {
      dir = ./.;
      runtime.files = [../../python/albedo_plugins/formatter.py ../../python/albedo_formatter.py];
    };
  };
}
