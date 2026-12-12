import Lean
import Lantern.CIRestoration
import Lantern.CapacityFollowup
import Lantern.Composition
import Lantern.Contract
import Lantern.Durability
import Lantern.Graph
import Lantern.HA
import Lantern.HA.Membership
import Lantern.Implementation
import Lantern.Query
import Lantern.Security
import Lantern.Service
import Lantern.Storage

open Lean Elab Command System

/-- Find all model sources, including new modules that no other module imports. -/
private partial def modelModules (dir : FilePath) (parent : Name) : IO (Array Name) := do
  let mut modules := #[]
  for entry in ← dir.readDir do
    if ← entry.path.isDir then
      modules := modules ++ (← modelModules entry.path (.str parent entry.fileName))
    else if entry.path.extension == some "lean" then
      if let some stem := entry.path.fileStem then
        modules := modules.push (.str parent stem)
  return modules

run_cmd do
  let env ← getEnv
  let modules := env.allImportedModuleNames
  let source := FilePath.mk (← getFileName)
  for moduleName in ← liftIO (modelModules (source.parent.getD "." / "Lantern") `Lantern) do
    unless modules.contains moduleName do
      throwError "Missing model import in Verify.lean: {moduleName}"
  let allowed := #[`propext, `Classical.choice, `Quot.sound]
  let mut checked : Nat := 0
  for (name, info) in env.constants.toList do
    if let some index := env.getModuleIdxFor? name then
      if Name.isPrefixOf `Lantern modules[index.toNat]! then
        if let .axiomInfo _ := info then
          throwError "Unexpected Lantern axiom: {name}"
        if let .thmInfo _ := info then
          for dependency in ← Lean.collectAxioms name do
            unless allowed.contains dependency do
              throwError "Theorem {name} depends on unexpected axiom {dependency}"
          checked := checked + 1
  unless checked > 0 do
    throwError "No Lantern theorems found"
  logInfo m!"Audited {checked} Lantern theorems and their axiom dependencies."
