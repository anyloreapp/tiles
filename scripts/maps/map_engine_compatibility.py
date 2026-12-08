"""Audited builder upgrades for resuming immutable package revisions."""

# The original plan and receipts retain their producer identity. The new
# publisher changes the S3 catalog key, locking and metadata handling only.
PILOT_ENGINE = "d410845134ca3f0a033f5cceb3caba7dfaee8eda82d763514654042768935452"
FLAT_CATALOG_ENGINE = "4903b20edb87c41ead5b743d2cdc29e4d0c7aa5c2857bc556736b619f5eb11fd"
# A shared render still cuts and checks each owner independently. The Moscow
# benchmark compared both complete cells and their external seams.
PAIRED_RENDER_ENGINE = "96f73e34993f918dd21088f77b10474cdd2cb49ee36becc086f8444d750bf56a"
# Publication adds a build marker and bucket lock; tile generation is unchanged.
TRACKED_BUILD_ENGINE = "8e830b0491a6663b57b05333b7a26d9342e04178972aaa28095149f051f18d47"
# Sampling recognizes an empty protobuf tile. Ownership, stored tile bytes,
# rendering and seam fingerprints are identical to the tracked publisher.
EMPTY_MVT_ENGINE = "b3ed5727be25ac643a091a68f3faa84d10d44c14cd7dd42b9beb72755ea90a89"
# Identical continuous render, ownership and seam checks. Only disk guards and
# the order and coordination of publication operations changed.
CONTINUOUS_ENGINE = "545b79803c6ffbd53963f598ac5f8c9969292942d90e519e1e16c21fcd0c883d"
CHECKED_PUBLISHER = "39124988cb97c35140901264522cd6b5aa5d4febdad2762b219cf60b1592a1fc"


def accepts_engine(producer, installed):
    return (producer == installed
            or (producer == CONTINUOUS_ENGINE and installed == CHECKED_PUBLISHER)
            or (producer == PILOT_ENGINE and installed == FLAT_CATALOG_ENGINE)
            or (producer in (PILOT_ENGINE, FLAT_CATALOG_ENGINE) and installed == PAIRED_RENDER_ENGINE)
            or (producer in (PILOT_ENGINE, FLAT_CATALOG_ENGINE, PAIRED_RENDER_ENGINE) and installed == TRACKED_BUILD_ENGINE)
            or (producer in (PILOT_ENGINE, FLAT_CATALOG_ENGINE, PAIRED_RENDER_ENGINE, TRACKED_BUILD_ENGINE)
                and installed == EMPTY_MVT_ENGINE))
