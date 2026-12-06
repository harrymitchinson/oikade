# Scenes

How to set several capabilities at once: a **look** is a set of values, a **scene** is a look with conditions, and your home's **scene list** ranks them, for every capability they write. A capability is set by the list or by [decisions](automations.md#decisions), never both. Pausing a scene and asking why a value is what it is are in [Working with a running home](working-with-a-home.md).

## Looks

```go
living := home.Room(Living, oikade.Lights)
warm := home.Look("warm-living").Set(living.On.To(true), living.Brightness.To(40))
```

`home.Look` takes a name, and its `Set` takes writes and other looks: a device's, a [group's or a room's](automations.md#groups-and-rooms). A look does nothing on its own: it's used in scenes and in the list's `Default`.

- **A room's write reaches each device in the room that has the capability,** of the kinds `home.Room` names, with one set to each device.
- **A light's colour is one write,** `living.Color.To(oikade.White(2700))` or `oikade.HS(30, 60)`, as in a [decision](automations.md#a-lights-colour).
- **The first part that writes a capability wins,** so to tweak a look, write the tweak before it. A room's lights and its plugs are different writes, so a look can turn off one and on the other.

## Scenes

```go
film := home.Scene("film", LivingTV.On).
	Set(LivingLamp.Brightness.To(15), LivingShutter.Position.To(100), warm)
evening := home.Scene("evening", oikade.Daily("19:00", "23:30")).Set(warm)
```

`home.Scene` takes a name and its [conditions](automations.md#conditions), all of which must be true, and its `Set` takes writes, looks and [other scenes](#scenes-inside-scenes). While `film` applies, the lamp is at 15 and the rest of the living room's lights at 40, and the shutter is closed.

What follows a scene changes when it applies, as a [case's](automations.md#decisions) lines do:

| Method | |
|---|---|
| `Delay(d)` | How long its conditions must stay true before it applies. |
| `Linger(d)` | How long it still applies after they stop being true. |
| `LingerUntil(t)` | It still applies after they stop being true until the next [time of day](automations.md#times-of-day) `t`. |
| `LatchUntil(c)` | Once it applies, it keeps applying until `c` is true, or a flow's `r.Release("scene/NAME")`. |

A scene's state is worked out once, as a [signal's](automations.md#signals) is, and the host keeps it under `scene/NAME`, so a scene with a `Linger` still applies after a restart. Looks and scenes share their names.

### Scenes inside scenes

```go
Porch = oikade.Device[oikade.DimmableLight]("hue/0x7", Garden) // in devices.go

garden := home.Room(Garden, oikade.Lights)
porchAfterDark := home.Scene("porch-after-dark", oikade.Daily(oikade.Sunset(0), oikade.Clock("23:00"))).
	Set(Porch.On.To(true))
away := home.Scene("away", oikade.Not(sensors.Occupied.Any())).
	Delay(30*time.Minute).
	Set(porchAfterDark, garden.On.To(false), lockUp)
```

A scene inside another applies while its own conditions and the outer scene's are true. While everyone's out after dark, the porch is on, and at 23:00 the porch's next part in `away`, the garden's lights, turns it off. Someone at home after dark leaves the porch as it is, as `porch-after-dark` is only in `away`.

- **An inner scene's `Delay` counts on its own conditions,** so it applies as soon as the outer scene does if its own have been true long enough.
- **Its `Linger` ends when the outer scene stops,** as nothing in it applies once the outer scene doesn't.
- **A scene with `LatchUntil` can't be inside another,** as its latch could start while the outer scene doesn't apply. Latch the outer scene, or rank the inner one in the list.
- **`oikade status` names the whole chain,** innermost first: `from scene/porch-after-dark, in scene/away`. A scene whose own conditions hold while none of the scenes it's in applies is `ready, but scene/away doesn't apply`.

## The scene list

```go
home.Scenes().
	OverrideFor(time.Hour).
	Rank(film, evening).
	Default(home.Look("living-off").Set(living.On.To(false)))
```

A home has one list, and it says which scene wins, for each capability of each device. It has three sections, top to bottom:

| Section | |
|---|---|
| `Safety(…)` | Looks, scenes and [flows](#looks-in-flows) a tap in the Home app, a wall switch or `oikade set` can't beat. |
| `Rank(…)` | Looks, scenes and flows a tap beats, for the capability it changes. |
| `Default(…)` | Looks, for what applies when nothing above does. |

- **The first that applies wins,** for each capability, and one that doesn't write it is skipped for it. Within a section, the order is the order of the arguments, and a second call adds to the end. The order of the calls doesn't matter.
- **A look used in two places ranks at each,** as `warm-living` does above, inside `film` and inside `evening`: each place a write is used is its own claim, named by where it is.
- **Every scene must be in the list.** A look needn't be, as a scene can use it.

### Taps

How long a tap wins is set per capability:

```go
home.Scenes().
	OverrideFor(time.Hour).
	OverrideFor(30*time.Minute, FrontLock.Locked, BackLock.Locked).
	Rank(away, night)
```

- **A call that names capabilities is theirs,** and one that names none is every other capability's. A capability is in one call.
- **`OverrideFor(d)`** has a tap win for `d`, whether or not a scene applied when it was made. **`OverrideUntilNext()`** has it win until the list's value for that capability next changes, so a light turned on in the evening goes off when the night starts. **`NoOverride()`** writes a tap back at once.
- **With no override call,** a tap wins until the list's value next changes.
- **A tap that a `Safety` scene beats is kept,** and wins if that scene stops within the tap's time.

### Limits

`Limits(FanCoil.On, oikade.Limits{MinimumOff: 5 * time.Minute})` holds back a capability the list writes, `Safety` scenes included, as a decision's [Limits](automations.md#limits) do.

### What nothing sets

A capability that nothing in the list applies to has no winner: nothing writes it, and it stays as the last scene left it. After a film, the shutter stays closed, unless a look in `Default` sets it. `oikade check` warns of each capability `Safety` or `Rank` writes and `Default` doesn't:

```console
Warning: hardware/overkiz/io-0000001/position is set only by scene/film, so once it stops nothing sets it, and it stays as it was left: a look in home.Scenes' Default is what it is then
```

## Looks in flows

```go
party := home.Look("party").Set(living.Brightness.To(100), LivingShutter.Position.To(100))
partyTime := home.Flow("party-time", func(r *oikade.FlowRun) {
	r.Set(party.For(2 * time.Hour))
}).At(oikade.Clock("20:00"))

home.Scenes().
	OverrideFor(time.Hour).
	Rank(partyTime, film, evening).
	Default(livingOff)
```

A look's `For`, `UntilNext` and `UntilReleased` claim its writes in a flow's [`Set`](writing-flows.md#setting-several-at-once), and the list ranks the flow where it names it, on each capability the list writes. At 20:00 the living room's lights go to 100 and the shutter closes, and they stay so if the TV goes on, as the flow is above `film`. At 22:00 the claims end together, so each lamp gets the film's look or the evening's in one set.

- **A flow in `Safety` beats a tap,** as a leak flow that shuts the mains valve should. Its claims there are Safety claims, and it [acts however late it is](writing-flows.md#running-late).
- **A flow the list doesn't name can't set what the list writes.** Its step is refused, and the run fails. On anything else, its `Set` is as it would be with no list.
- **A step's record is the writes it claimed,** so editing the look drops a run that set it and is waiting, at the next deploy or restart, as [editing the flow](writing-flows.md#changing-a-flow) does.

## Who sets a capability

Each device's capability is set by the list or by decisions:

| One device's capability, written by | |
|---|---|
| several places in the list | The first that applies. |
| the list, and a decision: the device's own, a group's or its room's | Refused by `oikade check`. |
| a room's write in the list, and the device's own or a group's decision | The decision: the room's write skips the device. |
| the list, and a flow's claim | The flow, where the list names it. A flow it doesn't name fails its run. |

A room's decision can't give way to the list, as the list may set its devices only some of the time. Move it into the list instead: its cases as scenes, in `Rank`, and its `Default` as a look in the list's `Default`. `oikade check`'s refusal says so.

## What `oikade check` refuses

Each refusal starts with where it is in your code, the file and line of the `To`, `Look`, `Scene` or list call it's about:

```
Error: home.go:42: scene/film writes hardware/hue/0x0017880100000001/brightness after scene/warm-living, which writes it whenever scene/film applies: move the write before scene/warm-living in scene/film
```

- **A write that can never win,** because a write above it applies whenever it does, in every place it's used and on every device it covers. That's a write above it with no condition, or the same scenes around it: a tweak written after its look, as above, a scene's write below a look's in the list, or a device's write below its group's. A room has devices your code doesn't declare, so a room's write below a device's is never refused, and nor is anything that turns on one condition implying another, or on a `Delay`, `Linger` or latch. A pause isn't counted: a tweak after its look is refused, though it would win while the look is paused.
- A look or a scene inside itself, directly or through others, and a scene with `LatchUntil` inside another.
- A look or a scene that writes nothing, and a scene the list doesn't reach.
- Two looks or scenes with one name, `home.Scenes` called twice, a flow named twice in the list, a capability in two override calls or two `Limits`, and a call that names a capability nothing in the list writes.
- A write twice in one look or scene, a read-only capability, and a group's write to a capability no member has.

## Pausing a scene

`oikade pause scene/lock-up` pauses a look or a scene everywhere it's used, and ends its writes' claims:

```console
$ oikade pause scene/lock-up
Paused scene/lock-up, in scene/away and scene/night, and ended its claims on hardware/nuki/0x4/locked
```

`oikade resume scene/lock-up` starts it again. A scene in `Safety` needs `--allow-safety`, as a [safety line](automations.md#safety-lines) does.

`oikade status` lists each look and scene, whether it applies and whether it's paused, and `oikade status scene/NAME` says why, which scenes it's in, and any of its writes that stopped, such as a room's write when no device there has reported the capability. A value a scene set says where it's from:

```console
CAPABILITY  VALUE  WHY
on          true   from scene/warm-living, in scene/film
brightness  15%    from scene/film
```
