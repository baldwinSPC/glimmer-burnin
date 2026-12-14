# Rack fixtures (#954)

Fixtures written for this project, served IN FRONT of the DMTF mockups in
`../dmtf`: a request is answered from `rack/<mockup>/<path>/index.json` when that
file exists, and from the unmodified DMTF mockup otherwise. The DMTF files stay
byte-identical to upstream.

- `public-power-shelf/PowerEquipment/PowerShelves/1/Mains` lists a third input
  circuit beside the mockup's two single-phase ones.
- `.../Mains/AC3` is a three-phase wye circuit (Circuit v1_10_0,
  `PhaseWiringType: ThreePhase5Wire`) with per-phase current and voltage. Its
  numbers are chosen to make the arithmetic checkable, not taken from any
  product: phase currents 30/33/27 A are a (max-min)/mean imbalance of 20%, and
  line-to-neutral voltages 245/250/255 V one of 4%.
