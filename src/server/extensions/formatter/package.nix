{
  perSystem = {mkGleamPackage, ...}: {
    gleamProjects."extensions/formatter" = mkGleamPackage {dir = ./.;};
  };
}
