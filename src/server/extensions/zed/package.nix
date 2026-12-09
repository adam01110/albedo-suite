{
  perSystem = {mkGleamPackage, ...}: {
    gleamProjects."extensions/zed" = mkGleamPackage {dir = ./.;};
  };
}
